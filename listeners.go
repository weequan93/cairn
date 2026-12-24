package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	_ "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type otlpServer struct {
	plogotlp.UnimplementedGRPCServer
	app *application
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
	case 503:
		code = codes.Unavailable
	}
	return status.Error(code, e.body.Message)
}

func (g *otlpServer) Export(ctx context.Context, request plogotlp.ExportRequest) (plogotlp.ExportResponse, error) {
	resp := plogotlp.NewExportResponse()
	md, _ := metadata.FromIncomingContext(ctx)
	values := md.Get("authorization")
	if len(values) != 1 || !strings.HasPrefix(values[0], "Bearer ") {
		return resp, status.Error(codes.Unauthenticated, "Bearer token required")
	}
	ip := ""
	if remote, ok := peer.FromContext(ctx); ok && remote.Addr != nil {
		ip = clientIP(g.app.options.Proxies, remote.Addr.String(), md.Get("x-forwarded-for"))
	}
	p, err := g.app.verify(strings.TrimPrefix(values[0], "Bearer "), "write", ip)
	if err != nil {
		return resp, grpcFailure(err)
	}
	select {
	case g.app.writing <- struct{}{}:
		defer func() { <-g.app.writing }()
	default:
		g.app.stats.throttled.Add(1)
		return resp, grpcFailure(limited())
	}
	b, err := fromOTLP(request, time.Now().UTC())
	if err != nil {
		return resp, status.Error(codes.InvalidArgument, err.Error())
	}
	key := ""
	if ids := md.Get("idempotency-key"); len(ids) == 1 {
		key = ids[0]
	}
	rec, err := g.app.accept(b, p, key)
	if err != nil {
		return resp, grpcFailure(err)
	}
	if rec.Rejected > 0 {
		resp.PartialSuccess().SetRejectedLogRecords(int64(rec.Rejected))
		resp.PartialSuccess().SetErrorMessage(strings.Join(rec.Errors, ", "))
	}
	return resp, nil
}

// The socket receiver uses one configured write identity. Syslog itself
// carries no Cairn API key, so peer networks are checked before parsing.
type syslogSink struct {
	app   *application
	token string
	peers []*net.IPNet
	rule  compiledRule
	queue chan sysMessage
}
type sysMessage struct{ ip, line string }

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
	sink := &syslogSink{app: a, token: key, rule: rule, queue: make(chan sysMessage, 256)}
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

func (s *syslogSink) flush(messages []sysMessage) {
	// Separate usage and source attribution even when peers share a socket.
	groups := make(map[string][]string)
	for _, m := range messages {
		groups[m.ip] = append(groups[m.ip], m.line)
	}
	for ip, lines := range groups {
		p, err := s.app.verify(s.token, "write", ip)
		if err != nil {
			s.app.stats.rejected.Add(uint64(len(lines)))
			continue
		}
		now := time.Now().UTC()
		var b batch
		for i, line := range lines {
			if !utf8.ValidString(line) {
				b.reject(i+1, "invalid UTF-8")
				continue
			}
			e := normalize(map[string]any{"message": line, "syslog_peer": ip}, "syslog", now)
			if len(p.Services) == 1 {
				e.Service = p.Services[0]
			}
			attrs := decodeObject(e.Attributes)
			rule := s.rule
			if p.Zone != nil {
				rule.zone = p.Zone
			}
			rule.apply(&e, attrs, now)
			e.Attributes = asText(attrs)
			if err = b.add(e, i+1); err != nil {
				break
			}
		}
		if err == nil {
			_, err = s.app.accept(b, p, "")
		}
		if err != nil {
			s.app.stats.rejected.Add(uint64(len(lines)))
			slog.Warn("syslog batch rejected", "records", len(lines), "error", err)
		}
	}
}

func (s *syslogSink) consume() {
	var pending []sysMessage
	bytes := 0
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	flush := func() {
		if len(pending) > 0 {
			s.flush(pending)
			pending = nil
			bytes = 0
		}
	}
	for {
		select {
		case m, ok := <-s.queue:
			if !ok {
				flush()
				return
			}
			pending = append(pending, m)
			bytes += len(m.line)
			if len(pending) >= 128 || bytes >= 512<<10 {
				flush()
			}
		case <-tick.C:
			flush()
		}
	}
}

const syslogLimit = 65536

// RFC 6587 octet-counting and newline-delimited framing.
func readSyslog(r *bufio.Reader) (string, error) {
	if first, err := r.Peek(1); err != nil {
		return "", err
	} else if first[0] >= '1' && first[0] <= '9' {
		var n int
		for i := 0; i < 6; i++ {
			c, err := r.ReadByte()
			if err != nil {
				return "", err
			}
			if c == ' ' && n > 0 && n <= syslogLimit {
				data := make([]byte, n)
				_, err = io.ReadFull(r, data)
				return string(data), err
			}
			if c < '0' || c > '9' {
				break
			}
			n = n*10 + int(c-'0')
		}
		return "", errors.New("invalid Syslog octet count")
	}
	data, err := r.ReadSlice('\n')
	if err == io.EOF && len(data) > 0 {
		err = nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(data), "\r\n"), nil
}

func (s *syslogSink) tcp(ctx context.Context, l net.Listener) {
	var active sync.WaitGroup
	defer active.Wait()
	slots := make(chan struct{}, 64)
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
			continue
		}
		active.Add(1)
		go func() {
			defer active.Done()
			defer func() { <-slots }()
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			reader := bufio.NewReaderSize(conn, syslogLimit)
			for {
				conn.SetReadDeadline(time.Now().Add(2 * time.Minute))
				line, err := readSyslog(reader)
				if err != nil {
					return
				}
				if line != "" {
					select {
					case s.queue <- sysMessage{ip, line}:
					case <-ctx.Done():
						return
					}
				}
			}
		}()
	}
}

func (s *syslogSink) udp(c net.PacketConn) {
	buf := make([]byte, syslogLimit)
	for {
		n, addr, err := c.ReadFrom(buf)
		if err != nil {
			return
		}
		ip := ipOf(addr.String())
		if n == 0 || !s.allowed(ip) {
			continue
		}
		select {
		case s.queue <- sysMessage{ip, strings.TrimRight(string(buf[:n]), "\r\n")}:
		default:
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
		opts := []grpc.ServerOption{grpc.MaxRecvMsgSize(maxBatch), grpc.MaxConcurrentStreams(16), grpc.MaxHeaderListSize(16384)}
		if tlsConfig != nil {
			opts = append(opts, grpc.Creds(credentials.NewTLS(tlsConfig.Clone())))
		}
		server := grpc.NewServer(opts...)
		plogotlp.RegisterGRPCServer(server, &otlpServer{app: a})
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
		consumer.Go(sink.consume)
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
