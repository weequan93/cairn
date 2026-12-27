package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	_ "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// otlpServer receives OTLP logs over gRPC. The service is registered as a
// stream although each call carries one message: a unary handler would run only
// after the whole message was in memory, before the key was looked at.
type otlpServer struct{ app *application }

const (
	otlpService = "opentelemetry.proto.collector.logs.v1.LogsService"
	// How long a message may take to arrive.
	receiveTimeout = 10 * time.Second
)

// wireCodec hands messages over as the bytes on the wire.
type wireCodec struct{}

func (wireCodec) Name() string { return "proto" }
func (wireCodec) Marshal(v any) ([]byte, error) {
	b, ok := v.(*[]byte)
	if !ok {
		return nil, fmt.Errorf("unexpected message %T", v)
	}
	return *b, nil
}
func (wireCodec) Unmarshal(data []byte, v any) error {
	b, ok := v.(*[]byte)
	if !ok {
		return fmt.Errorf("unexpected message %T", v)
	}
	*b = data
	return nil
}

func (g *otlpServer) serve(opts ...grpc.ServerOption) *grpc.Server {
	server := grpc.NewServer(append([]grpc.ServerOption{
		grpc.MaxRecvMsgSize(maxBatch), grpc.MaxConcurrentStreams(16), grpc.MaxHeaderListSize(16384), grpc.ForceServerCodec(wireCodec{}),
		// Fixed windows bound what arrives before anyone asked for it.
		grpc.InitialWindowSize(64 << 10), grpc.InitialConnWindowSize(1 << 20),
	}, opts...)...)
	server.RegisterService(&grpc.ServiceDesc{ServiceName: otlpService, Streams: []grpc.StreamDesc{{
		StreamName: "Export", Handler: func(_ any, stream grpc.ServerStream) error {
			err := g.app.guard("otlp grpc", func() error { return g.export(stream) })
			if errors.Is(err, errPanicked) {
				return grpcFailure(err)
			}
			return err
		},
	}}}, nil)
	return server
}

func grpcFailure(err error) error {
	var e *apiError
	if !errors.As(err, &e) {
		return status.Error(codes.Internal, "Cairn could not process the batch")
	}
	code := codes.InvalidArgument
	switch e.status {
	case 401:
		code = codes.Unauthenticated
	case 403:
		code = codes.PermissionDenied
	case 429, 413:
		code = codes.ResourceExhausted
		if e.body.Code == "RATE_LIMIT" {
			// Collectors drop a batch on ResourceExhausted and retry on this.
			code = codes.Unavailable
		}
	case 503:
		code = codes.Unavailable
	}
	return status.Error(code, e.body.Message)
}

func (g *otlpServer) export(stream grpc.ServerStream) error {
	ctx := stream.Context()
	md, _ := metadata.FromIncomingContext(ctx)
	values := md.Get("authorization")
	if len(values) != 1 || !strings.HasPrefix(values[0], "Bearer ") {
		return status.Error(codes.Unauthenticated, "Bearer token required")
	}
	ip := ""
	if remote, ok := peer.FromContext(ctx); ok && remote.Addr != nil {
		ip = clientIP(g.app.options.Proxies, remote.Addr.String(), md.Get("x-forwarded-for"))
	}
	p, err := g.app.verify(strings.TrimPrefix(values[0], "Bearer "), "write", ip)
	if err != nil {
		return grpcFailure(err)
	}
	place, ok := g.app.streams.open(tenantOrDefault(p.TenantID))
	if !ok {
		g.app.stats.throttled.Add(1)
		return grpcFailure(limited())
	}
	defer place.close()
	raw, err := receiveOne(stream, receiveTimeout, place.cut)
	if err == nil && !place.received() {
		err = errCut
	}
	if err != nil {
		if err == errCut {
			g.app.stats.throttled.Add(1)
		}
		return err
	}
	release, ok := g.app.acquireWrite(ctx, p.TenantID, false)
	if !ok {
		g.app.stats.throttled.Add(1)
		return grpcFailure(limited())
	}
	release = sync.OnceFunc(release)
	defer release()
	request := plogotlp.NewExportRequest()
	if err := request.UnmarshalProto(raw); err != nil {
		return status.Error(codes.InvalidArgument, "invalid OTLP logs request")
	}
	b, err := fromOTLP(request, time.Now().UTC())
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	key := ""
	if ids := md.Get("idempotency-key"); len(ids) == 1 {
		key = ids[0]
	}
	rec, err := g.app.acceptFrom(ctx, b, p, key, release)
	if err != nil {
		return grpcFailure(err)
	}
	resp := plogotlp.NewExportResponse()
	if rec.Rejected > 0 {
		resp.PartialSuccess().SetRejectedLogRecords(int64(rec.Rejected))
		resp.PartialSuccess().SetErrorMessage(strings.Join(rec.Errors, ", "))
	}
	out, err := resp.MarshalProto()
	if err != nil {
		return err
	}
	return stream.SendMsg(&out)
}

// gRPC does not show how much of a message has arrived, so every call in
// progress counts as one of the largest size. An organisation may have four.
// When all places are taken, the call that has waited longest for its message
// gives way, so calls that never send one cannot keep the others out.
const (
	tenantStreams = tenantBodies / maxBatch
	allStreams    = 24
	streamGrace   = time.Second
)

// Collectors retry on this status.
var errCut = status.Error(codes.Unavailable, "Ingestion busy, retry shortly")

type streamPlaces struct {
	mu   sync.Mutex
	list []*streamPlace // oldest first
}

type streamPlace struct {
	places *streamPlaces
	tenant string
	since  time.Time
	done   bool // its message is here
	cut    chan struct{}
}

func (s *streamPlaces) open(tenant string) (*streamPlace, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	own := 0
	for _, p := range s.list {
		if p.tenant == tenant {
			own++
		}
	}
	if own >= tenantStreams {
		return nil, false
	}
	if len(s.list) >= allStreams {
		n := slices.IndexFunc(s.list, func(p *streamPlace) bool { return !p.done })
		if n < 0 || time.Since(s.list[n].since) < streamGrace {
			return nil, false
		}
		close(s.list[n].cut)
		s.list = slices.Delete(s.list, n, n+1)
	}
	p := &streamPlace{places: s, tenant: tenant, since: time.Now(), cut: make(chan struct{})}
	s.list = append(s.list, p)
	return p, true
}

// received keeps the place until the call ends, unless it was already given away.
func (p *streamPlace) received() bool {
	p.places.mu.Lock()
	defer p.places.mu.Unlock()
	p.done = slices.Contains(p.places.list, p)
	return p.done
}

func (p *streamPlace) close() {
	p.places.mu.Lock()
	defer p.places.mu.Unlock()
	if n := slices.Index(p.places.list, p); n >= 0 {
		p.places.list = slices.Delete(p.places.list, n, n+1)
	}
}

// receiveOne reads the message of a call. Leaving the handler ends the stream,
// which also ends a read that is still waiting.
func receiveOne(stream grpc.ServerStream, limit time.Duration, cut <-chan struct{}) ([]byte, error) {
	type result struct {
		raw []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		var raw []byte
		err := stream.RecvMsg(&raw)
		done <- result{raw, err}
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case r := <-done:
		return r.raw, r.err
	case <-cut:
		return nil, errCut
	case <-timer.C:
		return nil, status.Error(codes.DeadlineExceeded, "The batch did not arrive in time")
	}
}

// The socket receiver uses one configured write identity. Syslog itself
// carries no Cairn API key, so peer networks are checked before parsing.
type syslogSink struct {
	app   *application
	token string
	peers []*net.IPNet
	rule  compiledRule
	queue chan sysMessage
	room  *semaphore.Weighted // bytes that may wait in the queue
}
type sysMessage struct {
	ip, line string
	at       time.Time
	bytes    int // of the whole message, if line is only its beginning
}

const (
	syslogWaiting      = 4096
	syslogWaitingBytes = 16 << 20
	syslogBatch        = 1024
	syslogBatchBytes   = 1 << 20
	syslogGather       = 200 * time.Millisecond
)

func (a *application) newSyslogSink(c configuration) (*syslogSink, error) {
	key, err := secret("SYSLOG_TOKEN")
	if err != nil {
		return nil, err
	}
	if key == "" {
		key, err = secret("WRITE_TOKEN")
		if err != nil {
			return nil, err
		}
	}
	if key == "" {
		return nil, errors.New("configure CAIRN_SYSLOG_TOKEN for the syslog receiver")
	}
	rule, _ := compileRule(ruleSpec{Kind: "syslog"})
	sink := &syslogSink{app: a, token: key, rule: rule, queue: make(chan sysMessage, syslogWaiting), room: semaphore.NewWeighted(syslogWaitingBytes)}
	for _, value := range c.SyslogPeers {
		_, network, err := net.ParseCIDR(strings.TrimSpace(value))
		if err != nil {
			return nil, fmt.Errorf("syslog peer: %w", err)
		}
		sink.peers = append(sink.peers, network)
	}
	return sink, nil
}

func (s *syslogSink) allowed(ip string) bool {
	addr := net.ParseIP(ip)
	if len(s.peers) == 0 {
		return addr.IsLoopback()
	}
	for _, network := range s.peers {
		if network.Contains(addr) {
			return true
		}
	}
	return false
}

// flush stores messages of any number of devices as one batch: a batch for each
// would need a commit for every few lines. A device cannot send again what is
// refused for a while, so that waits here, until ctx ends.
func (s *syslogSink) flush(ctx context.Context, messages []sysMessage) {
	key, now := newID("syslog"), time.Now().UTC()
	delay := 250 * time.Millisecond
	for {
		err := s.app.guard("syslog", func() error { return s.deliver(messages, key, now) })
		if err == nil {
			return
		}
		var refused *apiError
		var limit *quotaError
		var whole unusable
		broken := errors.Is(err, errPanicked) // and would be again
		if errors.As(err, &refused) || broken {
			switch {
			case broken || !errors.As(err, &whole) && (refused.status == 400 || refused.status == 403 || refused.status == 413):
				// One device must not cost the others their logs.
				if len(messages) > 1 {
					half := len(messages) / 2
					s.flush(ctx, messages[:half])
					s.flush(ctx, messages[half:])
					return
				}
				s.drop(messages, err)
				return
			case refused.status < 500 && refused.body.Code != "RATE_LIMIT":
				s.drop(messages, err)
				return
			}
		}
		wait := delay
		if errors.As(err, &limit) {
			wait = max(wait, time.Duration(limit.seconds)*time.Second)
		}
		delay = min(2*delay, 5*time.Second)
		select {
		case <-ctx.Done():
			s.drop(messages, err)
			return
		case <-time.After(wait):
		}
	}
}

func (s *syslogSink) drop(messages []sysMessage, err error) {
	s.app.stats.rejected.Add(uint64(len(messages)))
	slog.Warn("syslog batch rejected", "records", len(messages), "error", err)
}

// unusable is a refusal of the key itself, which holds for every message.
type unusable struct{ error }

func (u unusable) Unwrap() error { return u.error }

// deliver makes one attempt. Repeating it with the same key and time stores
// nothing twice.
func (s *syslogSink) deliver(messages []sysMessage, key string, now time.Time) error {
	p, err := s.app.verify(s.token, "write", messages[0].ip)
	if err != nil {
		return unusable{err}
	}
	rule := s.rule
	if p.Zone != nil {
		rule.zone = p.Zone
	}
	var b batch
	for i, m := range messages {
		if !utf8.ValidString(m.line) {
			b.reject(i+1, "invalid UTF-8")
			continue
		}
		at := m.at
		if at.IsZero() {
			at = now
		}
		e := normalize(map[string]any{"message": m.line, "syslog_peer": m.ip}, "syslog", at)
		if len(p.Services) == 1 {
			e.Service = p.Services[0]
		}
		attrs := decodeObject(e.Attributes)
		rule.apply(&e, attrs, at)
		if m.bytes > 0 {
			attrs["syslog_truncated_bytes"] = m.bytes
		}
		e.Attributes = asText(attrs)
		if !p.allows(e.Service) {
			// Counted here, because one such log would refuse the whole batch.
			b.reject(i+1, "the key does not allow this service")
			continue
		}
		if err = b.add(e, i+1); err != nil {
			return err
		}
	}
	if len(b.Errors) > 0 {
		slog.Warn("syslog messages rejected", "records", b.Rejected, "errors", b.Errors)
	}
	if len(b.events) == 0 {
		s.app.stats.rejected.Add(uint64(b.Rejected))
		return nil
	}
	if _, err = s.app.accept(b, p, key); err != nil {
		return err
	}
	s.noteSources(p, messages)
	return nil
}

// noteSources shows the other devices of a batch among those that use the key.
// The first was counted when the key was checked.
func (s *syslogSink) noteSources(p principal, messages []sysMessage) {
	if _, configured := s.app.bootstrap[digest(s.token)]; configured {
		return
	}
	seen := map[string]bool{messages[0].ip: true}
	err := inTx(s.app.catalog, func(tx *sql.Tx) error {
		for _, m := range messages {
			if seen[m.ip] {
				continue
			}
			seen[m.ip] = true
			if err := countCall(tx, p, m.ip, time.Now()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		slog.Warn("syslog devices not counted", "error", err)
	}
}

// consume gathers what arrives within a moment, or all that waited while the
// last batch was stored.
func (s *syslogSink) consume(ctx context.Context) {
	for {
		first, ok := <-s.queue
		if !ok {
			return
		}
		s.room.Release(first.size())
		pending, bytes := []sysMessage{first}, len(first.line)
		timer := time.NewTimer(syslogGather)
	gather:
		for len(pending) < syslogBatch && bytes < syslogBatchBytes {
			select {
			case m, ok := <-s.queue:
				if !ok {
					break gather
				}
				s.room.Release(m.size())
				pending = append(pending, m)
				bytes += len(m.line)
			case <-timer.C:
				break gather
			}
		}
		timer.Stop()
		s.flush(ctx, pending)
	}
}

func (m sysMessage) size() int64 { return int64(len(m.line)) + 64 }

const syslogLimit = 65536

// syslogPatience is how long a message that has begun may take to arrive.
const syslogPatience = 2 * time.Minute

// syslogConnections is how many devices can be connected at a time.
const syslogConnections = 1024

// RFC 6587 octet-counting and newline-delimited framing. Of a message above the
// limit it returns the beginning, and the size of all of it.
func readSyslog(r *bufio.Reader) (line string, whole int, err error) {
	if first, err := r.Peek(1); err != nil {
		return "", 0, err
	} else if first[0] >= '1' && first[0] <= '9' {
		var n int
		for i := 0; i < 7; i++ {
			c, err := r.ReadByte()
			if err != nil {
				return "", 0, err
			}
			if c == ' ' {
				data := make([]byte, min(n, syslogLimit))
				if _, err = io.ReadFull(r, data); err != nil {
					return "", 0, err
				}
				if n > syslogLimit {
					_, err = r.Discard(n - syslogLimit)
					return wholeRunes(data), n, err
				}
				return string(data), 0, nil
			}
			if c < '0' || c > '9' {
				break
			}
			n = n*10 + int(c-'0')
		}
		return "", 0, errSyslogFrame
	}
	var data []byte
	size := 0
	for {
		piece, err := r.ReadSlice('\n')
		size += len(piece)
		data = append(data, piece[:min(len(piece), syslogLimit+2-len(data))]...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil && (err != io.EOF || size == 0) {
			return "", 0, err
		}
		break
	}
	if text := strings.TrimRight(string(data), "\r\n"); len(text) <= syslogLimit {
		return text, 0, nil
	}
	return wholeRunes(data[:syslogLimit]), size, nil
}

var errSyslogFrame = errors.New("invalid Syslog octet count")

// wholeRunes drops a character that was cut at the end.
func wholeRunes(data []byte) string {
	for n := 1; n < utf8.UTFMax && n <= len(data); n++ {
		if c := data[len(data)-n]; utf8.RuneStart(c) {
			if !utf8.FullRune(data[len(data)-n:]) {
				data = data[:len(data)-n]
			}
			break
		}
	}
	return string(data)
}

func (s *syslogSink) tcp(ctx context.Context, l net.Listener) {
	var active sync.WaitGroup
	defer active.Wait()
	slots := make(chan struct{}, syslogConnections)
	var warned time.Time
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		ip := ipOf(conn.RemoteAddr().String())
		if !s.allowed(ip) {
			conn.Close()
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			conn.Close()
			s.app.stats.rejected.Add(1)
			if time.Since(warned) > time.Minute {
				warned = time.Now()
				slog.Warn("syslog connection refused: too many devices are connected", "ip", ip, "limit", syslogConnections)
			}
			continue
		}
		active.Add(1)
		go func() {
			defer active.Done()
			defer func() { <-slots }()
			defer conn.Close()
			defer func() {
				if cause := recover(); cause != nil {
					s.app.panicked("syslog connection", cause)
				}
			}()
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			reader := bufio.NewReader(conn)
			// A device may be silent for days. Closing its connection would lose the
			// next message, which it can still send without an error. TCP itself
			// finds out about devices that are gone. Only what has begun must end.
			if secure, ok := conn.(*tls.Conn); ok {
				conn.SetDeadline(time.Now().Add(syslogPatience))
				if secure.Handshake() != nil {
					return
				}
				conn.SetDeadline(time.Time{})
			}
			for {
				if _, err := reader.Peek(1); err != nil {
					return
				}
				conn.SetReadDeadline(time.Now().Add(syslogPatience))
				line, whole, err := readSyslog(reader)
				conn.SetReadDeadline(time.Time{})
				if err != nil {
					if ctx.Err() == nil {
						s.app.stats.rejected.Add(1)
						slog.Warn("syslog message not readable, connection closed", "ip", ip, "error", err)
					}
					return
				}
				if line != "" {
					m := sysMessage{ip: ip, line: line, at: time.Now().UTC(), bytes: whole}
					if s.room.Acquire(ctx, m.size()) != nil {
						return
					}
					select {
					case s.queue <- m:
					case <-ctx.Done():
						s.room.Release(m.size())
						return
					}
				}
			}
		}()
	}
}

func (s *syslogSink) udp(c net.PacketConn) {
	buf := make([]byte, syslogLimit)
	if conn, ok := c.(*net.UDPConn); ok {
		_ = conn.SetReadBuffer(4 << 20) // the system may allow less
	}
	for {
		n, addr, err := c.ReadFrom(buf)
		if err != nil {
			return
		}
		ip := ipOf(addr.String())
		if n == 0 || !s.allowed(ip) {
			continue
		}
		m := sysMessage{ip: ip, line: strings.TrimRight(string(buf[:n]), "\r\n"), at: time.Now().UTC()}
		if !s.room.TryAcquire(m.size()) {
			s.app.stats.rejected.Add(1)
			continue
		}
		select {
		case s.queue <- m:
		default:
			s.room.Release(m.size())
			s.app.stats.rejected.Add(1)
		}
	}
}

func (a *application) listeners(parent context.Context, c configuration, tlsConfig *tls.Config) (func(), error) {
	ctx, cancel := context.WithCancel(parent)
	var stops []func()
	var producers, consumer sync.WaitGroup
	var sink *syslogSink
	closeAll := func() {
		cancel()
		for _, stop := range stops {
			stop()
		}
		producers.Wait()
		if sink != nil {
			close(sink.queue)
			consumer.Wait()
		}
	}
	started := false
	defer func() {
		if !started {
			closeAll()
		}
	}()
	addr := func(port int) string { return net.JoinHostPort(c.Host, strconv.Itoa(port)) }
	if c.GRPC > 0 {
		l, err := net.Listen("tcp", addr(c.GRPC))
		if err != nil {
			return nil, err
		}
		var opts []grpc.ServerOption
		if tlsConfig != nil {
			opts = append(opts, grpc.Creds(credentials.NewTLS(tlsConfig.Clone())))
		}
		server := (&otlpServer{app: a}).serve(opts...)
		stops = append(stops, func() {
			done := make(chan struct{})
			go func() { server.GracefulStop(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				server.Stop()
			}
		})
		producers.Go(func() {
			if err := server.Serve(l); err != nil && ctx.Err() == nil {
				slog.Error("gRPC listener", "error", err)
			}
		})
	}
	if c.SyslogTCP+c.SyslogTLS+c.SyslogUDP > 0 {
		var err error
		if sink, err = a.newSyslogSink(c); err != nil {
			return nil, err
		}
		consumer.Go(func() { sink.consume(ctx) })
		for _, port := range []int{c.SyslogTCP, c.SyslogTLS} {
			if port == 0 {
				continue
			}
			l, err := net.Listen("tcp", addr(port))
			if err != nil {
				return nil, err
			}
			if port == c.SyslogTLS {
				l = tls.NewListener(l, tlsConfig.Clone())
			}
			stops = append(stops, func() { l.Close() })
			producers.Go(func() { sink.tcp(ctx, l) })
		}
		if c.SyslogUDP > 0 {
			packet, err := net.ListenPacket("udp", addr(c.SyslogUDP))
			if err != nil {
				return nil, err
			}
			stops = append(stops, func() { packet.Close() })
			producers.Go(func() { sink.udp(packet) })
		}
	}
	started = true
	return closeAll, nil
}
