// Package cairn sends structured logs asynchronously with bounded memory.
package cairn

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	batchLines     = 200
	batchBytes     = 1 << 20
	maxQueuedBytes = 8 << 20
	maxEventBytes  = 480 << 10
)

var (
	ErrFull     = errors.New("cairn: queue full")
	ErrClosed   = errors.New("cairn: client closed")
	ErrTooLarge = errors.New("cairn: event exceeds 480 KiB")
)

type Config struct {
	URL, Token, Service string
	// AllowHTTP explicitly opts into plaintext on non-loopback addresses.
	AllowHTTP bool
	// Queue bounds the number of pending events. The byte cap also applies.
	Queue    int
	Interval time.Duration
}

type Event struct {
	ID         string         `json:"log_id"`
	Timestamp  time.Time      `json:"timestamp"`
	Service    string         `json:"service"`
	Level      string         `json:"level"`
	TraceID    string         `json:"trace_id,omitempty"`
	Message    string         `json:"message"`
	Attributes map[string]any `json:"attributes,omitempty"`
}

type entry struct {
	data   []byte
	signal chan error
}

type Client struct {
	config      Config
	transport   *http.Client
	queue       chan entry
	done        chan struct{}
	mu          sync.Mutex
	closed      bool
	queuedBytes int
	finalErr    error
}

// NewFromEnv uses CAIRN_URL (defaults to local HTTP) and CAIRN_WRITE_TOKEN.
func NewFromEnv(service string) (*Client, error) {
	return New(Config{URL: os.Getenv("CAIRN_URL"), Token: os.Getenv("CAIRN_WRITE_TOKEN"), Service: service})
}
func New(c Config) (*Client, error) {
	if c.URL == "" {
		c.URL = "http://127.0.0.1:4318"
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || (u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("cairn: provide an HTTP(S) origin")
	}
	if u.Scheme != "https" && !c.AllowHTTP && u.Hostname() != "localhost" && !net.ParseIP(u.Hostname()).IsLoopback() {
		return nil, errors.New("cairn: use HTTPS for a remote endpoint")
	}
	if c.Token == "" || strings.ContainsAny(c.Token, "\r\n ") || strings.TrimSpace(c.Service) == "" || len(c.Service) > 128 {
		return nil, errors.New("cairn: set a write token and service")
	}
	if c.Queue == 0 {
		c.Queue = 2048
	}
	if c.Interval == 0 {
		c.Interval = 500 * time.Millisecond
	}
	if c.Queue < 1 || c.Queue > 100000 || c.Interval < time.Millisecond {
		return nil, errors.New("cairn: invalid queue or interval")
	}
	u.Path = "/ingest/ndjson"
	c.URL = u.String()
	client := &Client{config: c, queue: make(chan entry, c.Queue), done: make(chan struct{}), transport: &http.Client{
		Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	go client.loop()
	return client, nil
}

// Log snapshots the attributes before returning. A nil error indicates the
// event is queued. Call Flush or Close to check delivery.
func (c *Client) Log(e Event) error {
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now().UTC()
	}
	if e.ID == "" {
		var entropy [12]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			return err
		}
		e.ID = strconv.FormatInt(time.Now().UnixMilli(), 10) + "-" + hex.EncodeToString(entropy[:])
	}
	e.Service = c.config.Service
	if e.Level == "" {
		e.Level = "INFO"
	}
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(data) > maxEventBytes {
		return ErrTooLarge
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	if c.queuedBytes+len(data) > maxQueuedBytes {
		return ErrFull
	}
	select {
	case c.queue <- entry{data: data}:
		c.queuedBytes += len(data)
		return nil
	default:
		return ErrFull
	}
}

// Flush waits for all earlier events and reports delivery failures.
func (c *Client) Flush(ctx context.Context) error {
	signal := make(chan error, 1)
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return ErrClosed
		}
		sent := false
		select {
		case c.queue <- entry{signal: signal}:
			sent = true
		default:
		}
		c.mu.Unlock()
		if sent {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
	select {
	case err := <-signal:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops admission and drains the queue. A canceled context only stops
// waiting. Calling Close again waits for the same worker.
func (c *Client) Close(ctx context.Context) error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.queue)
	}
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return c.finalErr
	}
}

func (c *Client) loop() {
	defer close(c.done)
	ticker := time.NewTicker(c.config.Interval)
	defer ticker.Stop()
	var batch bytes.Buffer
	count := 0
	var failure error
	flush := func() {
		if count == 0 {
			return
		}
		if err := c.send(batch.Bytes(), count); err != nil && failure == nil {
			failure = err
		}
		count = 0
		batch.Reset()
	}
	for {
		select {
		case item, ok := <-c.queue:
			if !ok {
				flush()
				c.finalErr = failure
				return
			}
			if item.signal != nil {
				flush()
				item.signal <- failure
				failure = nil
				continue
			}
			c.mu.Lock()
			c.queuedBytes -= len(item.data)
			c.mu.Unlock()
			if batch.Len()+len(item.data)+1 > batchBytes {
				flush()
			}
			batch.Write(item.data)
			batch.WriteByte('\n')
			count++
			if count >= batchLines {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

func (c *Client) send(data []byte, count int) error {
	var last error
	key := rand.Text()
	for attempt := 0; attempt < 4; attempt++ {
		delay := time.Duration(1<<attempt) * 250 * time.Millisecond
		req, err := http.NewRequest(http.MethodPost, c.config.URL, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-ndjson")
		req.Header.Set("Authorization", "Bearer "+c.config.Token)
		req.Header.Set("Idempotency-Key", key)
		response, err := c.transport.Do(req)
		if err != nil {
			last = err
		} else {
			status := response.StatusCode
			raw, readErr := io.ReadAll(io.LimitReader(response.Body, 64<<10))
			response.Body.Close()
			if status == 200 && readErr == nil {
				var ack struct{ Accepted, Duplicates, Rejected, Truncated int }
				if readErr = json.Unmarshal(raw, &ack); readErr == nil {
					if ack.Rejected != 0 || ack.Accepted+ack.Duplicates != count {
						return errors.New("cairn: incomplete batch acknowledgement")
					}
					if ack.Truncated > 0 {
						return errors.New("cairn: server truncated fields in accepted records")
					}
					return nil
				}
			}
			if readErr != nil {
				last = errors.New("cairn: unreadable batch acknowledgement")
			} else {
				last = fmt.Errorf("cairn: write failed (HTTP %d)", status)
			}
			if status != 200 && status != 408 && status != 429 && status < 500 {
				return last
			}
			if seconds, err := strconv.Atoi(response.Header.Get("Retry-After")); err == nil && seconds > 0 {
				delay = time.Duration(min(seconds, 30)) * time.Second
			}
		}
		if attempt < 3 {
			time.Sleep(delay)
		}
	}
	return last
}
