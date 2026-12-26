package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang/snappy"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestCompatibleIngest(t *testing.T) {
	s := testStore(t, t.TempDir())
	h := s.handler("write", "read")
	bulk := []byte(`{"index":{"_index":"backend","_id":"a"}}
{"message":"indexed","service":"http"}
{"delete":{"_id":"does-not-exist"}}
{"create":{"_id":"b"}}
{"msg":"created","service":"http"}`)
	for range 2 {
		data := post(t, h, "/_bulk", "write", "application/x-ndjson", "", "", bulk, 200)
		if !bytes.Contains(data, []byte(`"errors":true`)) || !bytes.Contains(data, []byte(`"status":201`)) {
			t.Fatal(string(data))
		}
	}
	now := time.Now().UTC()
	loki := fmt.Sprintf(`{"streams":[{"stream":{"app":"metrics","level":"WARN"},"values":[["%d","loki json",{"trace_id":"ref"}]]}]}`, now.UnixNano())
	post(t, h, "/loki/api/v1/push", "write", "application/json", "", "", []byte(loki), 204)
	field := func(id int, data []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, protowire.Number(id), protowire.BytesType), data)
	}
	ts := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), uint64(now.Unix()))
	entry := append(field(1, ts), field(2, []byte("loki binary"))...)
	labels := []byte(`{service="metrics", level="info"}`)
	push := field(1, append(field(1, labels), field(2, entry)...))
	post(t, h, "/loki/api/v1/push", "write", "application/x-protobuf", "snappy", "", snappy.Encode(nil, push), 204)
	post(t, h, "/loki/api/v1/push", "write", "application/x-protobuf", "", "", []byte("garbage"), 400)
	post(t, h, "/ingest/text?service=api", "write", "text/plain", "", "", []byte(`level=error trace_id=ABC msg="database slow"
plain text`), 200)
	w := &window{now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Minute).Format(time.RFC3339)}
	res := runQuery(t, s, queryInput{SQL: "select * from logs", Range: *w})
	if res.Count != 6 {
		t.Fatal(res.Count, res)
	}
	data, _ := json.Marshal(res.Rows)
	for _, piece := range []string{"loki binary", "loki json", "indexed", "created", "plain text", "database slow", "ABC", "WARN", "ERROR"} {
		if !strings.Contains(string(data), piece) {
			t.Fatal(piece, string(data))
		}
	}
	post(t, h, "/ingest/ndjson?history=true&service=archive", "write", "application/x-ndjson", "", "", []byte(`{"timestamp":"2001-01-01T16:59:00+08:00","message":"backfill"}`), 200)
	historical := &window{"2001-01-01T08:58:00Z", "2001-01-01T09:00:00Z"}
	if res = runQuery(t, s, queryInput{SQL: "select service from logs", Range: *historical}); res.Count != 1 || res.Rows[0][0] != "archive" {
		t.Fatal(res)
	}
}

func TestSyslogFrames(t *testing.T) {
	r := bufio.NewReader(strings.NewReader("5 hello6 world!<13>test\r\n"))
	for _, want := range []string{"hello", "world!", "<13>test"} {
		got, _, err := readSyslog(r)
		if err != nil || got != want {
			t.Fatal(err, got)
		}
	}
	if _, _, err := readSyslog(bufio.NewReader(strings.NewReader("9999999 x"))); err == nil {
		t.Fatal("accepted oversized frame")
	}
	// Of a long message the beginning is kept, and the next one is not lost.
	long := strings.Repeat("x", syslogLimit-1) + "日志"
	for name, stream := range map[string]string{"lines": long + "\nnext\n", "counted": fmt.Sprintf("%d %s4 next", len(long), long)} {
		r := bufio.NewReader(strings.NewReader(stream))
		if got, whole, err := readSyslog(r); err != nil || got != long[:syslogLimit-1] || whole < len(long) {
			t.Fatal(name, len(got), whole, err)
		}
		if got, whole, err := readSyslog(r); err != nil || got != "next" || whole != 0 {
			t.Fatal(name, "after a long message:", got, whole, err)
		}
	}
	exact := strings.Repeat("y", syslogLimit)
	if got, whole, err := readSyslog(bufio.NewReader(strings.NewReader(exact + "\r\n"))); err != nil || got != exact || whole != 0 {
		t.Fatal("at the limit:", len(got), whole, err)
	}
}

func TestReadParquetImport(t *testing.T) {
	s := testStore(t, t.TempDir())
	if _, err := s.ingest(batch{events: []event{{ID: "read", Service: "api", Attributes: `{"value":1}`, Timestamp: time.Now().UTC(), Message: "line"}}}, ""); err != nil {
		t.Fatal(err)
	}
	var got []byte
	if err := streamParquet(t.Context(), s.path(s.files[0].Path), func(raw []byte) error { got = raw; return nil }); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(got, []byte(`"attributes":{"value":1}`)) {
		t.Fatal(string(got))
	}
}

func loopbackTLS(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg := x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "loopback"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, &cfg, &cfg, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}, &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"}
}

func TestNetworkProtocols(t *testing.T) {
	if os.Getenv("CAIRN_TEST_NETWORK") != "1" {
		t.Skip("set CAIRN_TEST_NETWORK=1 for local listener tests")
	}
	dir := t.TempDir()
	s := testStore(t, dir)
	t.Setenv("CAIRN_SYSLOG_TOKEN", "write")
	t.Setenv("CAIRN_SYSLOG_TOKEN_FILE", "")
	t.Setenv("CAIRN_WRITE_TOKEN", "write")
	t.Setenv("CAIRN_WRITE_TOKEN_FILE", "")
	app, c := adminApp(t, s)
	serverTLS, clientTLS := loopbackTLS(t)
	var ports []int
	var sockets []net.Listener
	for range 4 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		sockets = append(sockets, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}
	for _, l := range sockets {
		l.Close()
	}
	addr := func(port int) string { return "127.0.0.1:" + strconv.Itoa(port) }
	config := configuration{Host: "127.0.0.1", GRPC: ports[0], SyslogTCP: ports[1], SyslogTLS: ports[2], SyslogUDP: ports[3]}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	stop, err := app.listeners(ctx, config, serverTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	conn, err := grpc.NewClient(addr(ports[0]), grpc.WithTransportCredentials(credentials.NewTLS(clientTLS)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := plogotlp.NewGRPCClient(conn)
	req := plogotlp.NewExportRequest()
	req.Logs().ResourceLogs().AppendEmpty().ScopeLogs().AppendEmpty().LogRecords().AppendEmpty().Body().SetStr("protobuf export")
	if _, err = client.Export(ctx, req); status.Code(err) != codes.Unauthenticated {
		t.Fatal(err)
	}
	if _, err = client.Export(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer write"), req); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{1, 2, 3} {
		var socket net.Conn
		switch i {
		case 1:
			socket, err = net.DialTimeout("tcp", addr(ports[i]), 3*time.Second)
		case 2:
			socket, err = tls.Dial("tcp", addr(ports[i]), clientTLS)
		case 3:
			socket, err = net.Dial("udp", addr(ports[i]))
		}
		if err != nil {
			t.Fatal(err)
		}
		line := fmt.Sprintf("<11>1 %s host api 1 ID - syslog-%d", time.Now().UTC().Format(time.RFC3339), i)
		if i == 2 {
			line = fmt.Sprintf("%d %s", len(line), line)
		} else {
			line += "\n"
		}
		if _, err = socket.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
		socket.Close()
	}
	for {
		usage, err := s.usageSummary()
		if err != nil {
			t.Fatal(err)
		}
		if usage.Rows == 4 {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("syslog records missing", usage.Rows)
		}
		time.Sleep(50 * time.Millisecond)
	}
	server := httptest.NewServer(c.h)
	defer server.Close()
	file := filepath.Join(t.TempDir(), "history.ndjson")
	if err = os.WriteFile(file, []byte(`{"timestamp":"2010-01-01T00:00:00Z","msg":"old data"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = uploadCommand(ctx, []string{"-url", server.URL, "-service", "history", file}); err != nil {
			t.Fatal(err)
		}
	}
	usage, _ := s.usageSummary()
	if usage.Rows != 5 {
		t.Fatal("import retry", usage)
	}
}
