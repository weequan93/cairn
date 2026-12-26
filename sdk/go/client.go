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
	// ErrUnreachable is wrapped by the errors of Flush and Close.
	ErrUnreachable = errors.New("cairn: server could not be reached")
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

// While someone waits for a flush, this many failures in a row end the wait.
const (
	flushTries = 4
	maxWait    = 30 * time.Second
)

type Client struct {
	config    Config
	transport *http.Client
	wake      chan struct{} // there is enough to send
	hurry     chan struct{} // someone waits

	mu                 sync.Mutex
	changed            chan struct{} // closed and replaced after each attempt
	queue              [][]byte
	queuedBytes        int
	submitted, settled int
	target             int // settle this many without waiting for more
	misses             int // failed attempts so far
	closed, stopped    bool
	failure            error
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
	client := &Client{config: c, wake: make(chan struct{}, 1), hurry: make(chan struct{}, 1), changed: make(chan struct{}), transport: &http.Client{
		Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	go client.loop()
	return client, nil
}

// Log snapshots the attributes before returning. A nil error indicates the
// event is queued. Call Flush or Close to check delivery. While Cairn cannot be
// reached the queue is kept and sent later. ErrFull means it has no room left.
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
		e.Attributes = plain(e.Attributes, 0).(map[string]any)
		if data, err = json.Marshal(e); err != nil {
			return err
		}
	}
	if len(data) > maxEventBytes {
		return ErrTooLarge
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	if c.queuedBytes+len(data) > maxQueuedBytes || len(c.queue) >= c.config.Queue {
		if c.failure == nil {
			c.failure = ErrFull
		}
		return ErrFull
	}
	c.queue = append(c.queue, data)
	c.queuedBytes += len(data)
	c.submitted++
	if c.ready() {
		signal(c.wake)
	}
	return nil
}

// plain copies attributes with everything JSON cannot hold turned into text.
func plain(value any, depth int) any {
	if depth > 20 {
		return "<too deep>"
	}
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = plain(item, depth+1)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = plain(item, depth+1)
		}
		return out
	}
	if _, err := json.Marshal(value); err != nil {
		return fmt.Sprintf("%+v", value)
	}
	return value
}

func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// ready reports whether to send without waiting for the interval.
func (c *Client) ready() bool {
	return len(c.queue) >= batchLines || c.queuedBytes >= batchBytes || c.target > c.settled || c.closed
}

func (c *Client) announce() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// wait returns once all earlier events are settled. It fails after several
// failed attempts in a row; the events stay queued. The caller holds c.mu.
func (c *Client) wait(ctx context.Context) error {
	target := c.submitted
	c.target = max(c.target, target)
	signal(c.hurry)
	settled, misses := c.settled, c.misses
	for c.settled < target {
		changed := c.changed
		c.mu.Unlock()
		var err error
		select {
		case <-changed:
		case <-ctx.Done():
			err = ctx.Err()
		}
		c.mu.Lock()
		if err != nil {
			return err
		}
		if c.settled != settled {
			settled, misses = c.settled, c.misses
		} else if c.misses-misses >= flushTries {
			return fmt.Errorf("%w, %d events are waiting", ErrUnreachable, target-c.settled)
		}
	}
	return nil
}

func (c *Client) report() error {
	err := c.failure
	c.failure = nil
	return err
}

// Flush waits for all earlier events and reports delivery failures.
func (c *Client) Flush(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	if err := c.wait(ctx); err != nil {
		return err
	}
	return c.report()
}

// Close stops admission and drains the queue. A canceled context only stops
// waiting. When Cairn cannot be reached the remaining events are given up.
func (c *Client) Close(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if err := c.wait(ctx); err != nil {
		if !errors.Is(err, ErrUnreachable) {
			return err
		}
		c.stopped = true
		err = fmt.Errorf("%w, %d events were not sent", ErrUnreachable, c.submitted-c.settled)
		c.queue, c.queuedBytes, c.settled = nil, 0, c.submitted
		signal(c.hurry)
		return err
	}
	return c.report()
}

func (c *Client) loop() {
	ticker := time.NewTicker(c.config.Interval)
	defer ticker.Stop()
	for {
		c.mu.Lock()
		if c.closed && len(c.queue) == 0 {
			c.mu.Unlock()
			return
		}
		ready := c.ready()
		c.mu.Unlock()
		if !ready {
			select {
			case <-c.wake:
				continue
			case <-c.hurry:
				continue
			case <-ticker.C:
			}
		}
		var batch bytes.Buffer
		count := 0
		c.mu.Lock()
		for count < batchLines && count < len(c.queue) && batch.Len()+len(c.queue[count])+1 <= batchBytes {
			batch.Write(c.queue[count])
			batch.WriteByte('\n')
			count++
		}
		c.queue = c.queue[count:]
		c.queuedBytes -= batch.Len() - count
		c.mu.Unlock()
		if count == 0 {
			continue
		}
		err := c.deliver(batch.Bytes(), count)
		c.mu.Lock()
		if c.stopped {
			c.mu.Unlock()
			return
		}
		if c.failure == nil {
			c.failure = err
		}
		c.settled += count
		c.announce()
		c.mu.Unlock()
	}
}

// deliver keeps trying while Cairn cannot be reached: the queue holds what is
// logged meanwhile. Only a refusal, or Close giving up, ends it.
func (c *Client) deliver(data []byte, count int) error {
	key := rand.Text()
	delay := 250 * time.Millisecond
	for {
		again, after, err := c.send(data, count, key)
		if !again {
			return err
		}
		c.mu.Lock()
		c.misses++
		c.announce()
		c.mu.Unlock()
		timer := time.NewTimer(max(delay, after))
		select {
		case <-timer.C:
			delay = min(delay*2, maxWait)
		case <-c.hurry:
			delay = 250 * time.Millisecond
		}
		timer.Stop()
		c.mu.Lock()
		stopped := c.stopped
		c.mu.Unlock()
		if stopped {
			return err
		}
	}
}

// send makes one attempt and says whether, and how much later, to try again.
func (c *Client) send(data []byte, count int, key string) (again bool, after time.Duration, err error) {
	req, err := http.NewRequest(http.MethodPost, c.config.URL, bytes.NewReader(data))
	if err != nil {
		return false, 0, err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	req.Header.Set("Authorization", "Bearer "+c.config.Token)
	req.Header.Set("Idempotency-Key", key)
	response, err := c.transport.Do(req)
	if err != nil {
		return true, 0, err
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	response.Body.Close()
	status := response.StatusCode
	if status == 200 {
		var ack struct{ Accepted, Duplicates, Rejected, Truncated int }
		if err != nil || json.Unmarshal(raw, &ack) != nil {
			return true, 0, errors.New("cairn: unreadable batch acknowledgement")
		}
		if ack.Rejected != 0 || ack.Accepted+ack.Duplicates != count {
			return false, 0, errors.New("cairn: incomplete batch acknowledgement")
		}
		if ack.Truncated > 0 {
			return false, 0, errors.New("cairn: server truncated fields in accepted records")
		}
		return false, 0, nil
	}
	err = fmt.Errorf("cairn: write failed (HTTP %d)", status)
	if status != 408 && status != 429 && status < 500 {
		return false, 0, err
	}
	if seconds, bad := strconv.Atoi(response.Header.Get("Retry-After")); bad == nil && seconds > 0 {
		after = time.Duration(min(seconds, 30)) * time.Second
	}
	return true, after, err
}
