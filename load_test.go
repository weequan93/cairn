package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Opt-in Docker exercise. The load generator and ephemeral TLS authority run
// on the host, the resource limits apply to the unmodified deployment image.
func TestMixedProtocolLoad(t *testing.T) {
	if os.Getenv("CAIRN_TEST_LOAD") != "1" {
		t.Skip("set CAIRN_TEST_LOAD=1 after building cairn:verification")
	}
	write, read := randomText(24), randomText(24)
	for k, v := range map[string]string{"WRITE_TOKEN": write, "READ_TOKEN": read, "ADMIN_PASSWORD": randomText(24),
		"SYSLOG_PEERS": "127.0.0.1/32,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16"} {
		t.Setenv("CAIRN_"+k, v)
	}
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	server, clientTLS := loopbackTLS(t)
	dir := t.TempDir()
	cert := server.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	// Only these two short-lived fixtures are copied into the test container.
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	for name, block := range map[string]*pem.Block{
		certFile: {Type: "CERTIFICATE", Bytes: cert.Certificate[0]}, keyFile: {Type: "PRIVATE KEY", Bytes: key},
	} {
		if err := os.WriteFile(name, pem.EncodeToMemory(block), 0644); err != nil {
			t.Fatal(err)
		}
	}
	ports := []string{"4318/tcp", "4317/tcp", "5514/tcp", "5514/udp", "6514/tcp"}
	args := []string{"create", "--cpus=1", "--memory=1g", "--memory-swap=1g", "--security-opt", "no-new-privileges", "--cap-drop=ALL",
		"-e", "CAIRN_ADMIN_PASSWORD", "-e", "CAIRN_READ_TOKEN", "-e", "CAIRN_WRITE_TOKEN", "-e", "CAIRN_SYSLOG_PEERS"}
	for _, port := range ports {
		args = append(args, "-p", "127.0.0.1::"+port)
	}
	cid := docker(append(args, "cairn:verification", "serve", "-allow-http", "-tls-cert", "/tmp/cert.pem", "-tls-key", "/tmp/key.pem",
		"-grpc-port", "4317", "-syslog-tcp", "5514", "-syslog-udp", "5514", "-syslog-tls", "6514")...)
	if len(cid) != 64 || strings.ContainsAny(cid, " \n") {
		t.Fatalf("unexpected Docker create response: %s", cid)
	}
	defer func() {
		if t.Failed() {
			out, _ := exec.Command("docker", "logs", "--tail", "10", cid).CombinedOutput()
			t.Log(string(out))
		}
		docker("rm", "--force", cid)
	}()
	docker("cp", certFile, cid+":/tmp/cert.pem")
	docker("cp", keyFile, cid+":/tmp/key.pem")
	docker("start", cid)
	address := map[string]string{}
	for _, port := range ports {
		addr := docker("port", cid, port)
		if !strings.HasPrefix(addr, "127.0.0.1:") {
			t.Fatal("unexpected listener", addr)
		}
		address[port] = addr
	}
	limit := strings.Fields(docker("exec", cid, "cat", "/sys/fs/cgroup/cpu.max", "/sys/fs/cgroup/memory.max"))
	if len(limit) != 3 || limit[0] != limit[1] || limit[2] != "1073741824" {
		t.Fatal(limit)
	}
	client := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{TLSClientConfig: clientTLS.Clone()}}
	defer client.CloseIdleConnections()
	base := "https://" + address[ports[0]]
	for i := 0; ; i++ {
		resp, err := client.Get(base + "/readyz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if i > 80 {
			t.Fatal("startup timeout", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	conn, err := grpc.NewClient(address[ports[1]], grpc.WithTransportCredentials(credentials.NewTLS(clientTLS.Clone())))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	grpcLogs := plogotlp.NewGRPCClient(conn)
	var retries atomic.Int64
	call := func(path, token, media, id string, body []byte) ([]byte, error) {
		for {
			req, err := http.NewRequestWithContext(ctx, "POST", base+path, bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", media)
			req.Header.Set("Authorization", "Bearer "+token)
			if id != "" {
				req.Header.Set("Idempotency-Key", id)
			}
			resp, err := client.Do(req)
			if err != nil {
				return nil, err
			}
			raw, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				return nil, err
			}
			if resp.StatusCode == 429 {
				retries.Add(1)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(time.Second):
				}
				continue
			}
			if resp.StatusCode/100 != 2 {
				return nil, fmt.Errorf("%s: HTTP %d %s", path, resp.StatusCode, raw)
			}
			return raw, nil
		}
	}
	const batches, perBatch, syslogCount = 32, 512, 100
	otlp := func(name string, offset int) plogotlp.ExportRequest {
		req := plogotlp.NewExportRequest()
		rs := req.Logs().ResourceLogs().AppendEmpty()
		rs.Resource().Attributes().PutStr("service.name", name)
		records := rs.ScopeLogs().AppendEmpty().LogRecords()
		for i := range perBatch {
			rec := records.AppendEmpty()
			rec.Attributes().PutStr("log_id", fmt.Sprintf("%s-%d", name, i+offset))
			rec.Body().SetStr("scheduled work completed")
		}
		return req
	}
	post := func(name string, n int) error {
		id := fmt.Sprintf("batch-%s-%d", name, n)
		offset := n * perBatch
		if name == "grpc" {
			request := otlp(name, offset)
			auth := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+write, "idempotency-key", id)
			for {
				res, e := grpcLogs.Export(auth, request)
				if status.Code(e) == codes.ResourceExhausted {
					retries.Add(1)
					time.Sleep(time.Second)
					continue
				}
				if e != nil {
					return e
				}
				if res.PartialSuccess().RejectedLogRecords() != 0 {
					return fmt.Errorf("partial gRPC success")
				}
				return nil
			}
		}
		var body bytes.Buffer
		path, media := "/ingest/ndjson", "application/x-ndjson"
		switch name {
		case "otlp":
			path, media = "/v1/logs", "application/x-protobuf"
			raw, e := otlp(name, offset).MarshalProto()
			if e != nil {
				return e
			}
			body.Write(raw)
		case "loki":
			path, media = "/loki/api/v1/push", "application/json"
			values := make([][2]string, perBatch)
			now := time.Now().UnixNano()
			for i := range perBatch {
				values[i] = [2]string{strconv.FormatInt(now+int64(i), 10), fmt.Sprintf("app event %d", i+offset)}
			}
			if err := json.NewEncoder(&body).Encode(map[string]any{"streams": []any{map[string]any{"stream": map[string]string{"service": name}, "values": values}}}); err != nil {
				return err
			}
		case "text":
			path, media = "/ingest/text?service=text&format=logfmt", "text/plain"
			for i := range perBatch {
				fmt.Fprintf(&body, "level=info event=%d action=complete\n", i+offset)
			}
		default:
			if name == "bulk" {
				path = "/_bulk"
			}
			for i := range perBatch {
				if name == "bulk" {
					body.WriteString("{\"index\":{}}\n")
				}
				fmt.Fprintf(&body, "{\"service\":%q,\"message\":\"work completed\",\"log_id\":\"%s-%d\"}\n", name, name, i+offset)
			}
		}
		raw, e := call(path, write, media, id, body.Bytes())
		if e != nil {
			return e
		}
		switch name {
		case "loki":
			return nil
		case "bulk":
			var b bulkResponse
			if json.Unmarshal(raw, &b) != nil || b.Errors || len(b.Items) != perBatch {
				return fmt.Errorf("incomplete bulk receipt")
			}
		case "otlp":
			got := plogotlp.NewExportResponse()
			if got.UnmarshalProto(raw) != nil || got.PartialSuccess().RejectedLogRecords() != 0 {
				return fmt.Errorf("partial HTTP protobuf success")
			}
		default:
			var rec receipt
			if json.Unmarshal(raw, &rec) != nil || rec.Accepted != perBatch {
				return fmt.Errorf("incomplete receipt: %s", raw)
			}
		}
		return nil
	}
	sendSyslog := func(name, addr string) error {
		netw := "tcp"
		if name == "udp" {
			netw = "udp"
		}
		c, err := net.DialTimeout(netw, addr, 4*time.Second)
		if err != nil {
			return err
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(30 * time.Second))
		if name == "tls" {
			c = tls.Client(c, clientTLS.Clone())
		}
		for i := range syslogCount {
			logLine := fmt.Sprintf("<14>1 %s host %s 1 ID - event %d", time.Now().UTC().Format(time.RFC3339Nano), name, i)
			if name == "tls" {
				logLine = fmt.Sprintf("%d %s", len(logLine), logLine)
			} else {
				logLine += "\n"
			}
			if _, e := io.WriteString(c, logLine); e != nil {
				return e
			}
			time.Sleep(20 * time.Millisecond)
		}
		return nil
	}
	start := time.Now().UTC()
	var wg sync.WaitGroup
	expected := map[string]int{}
	for _, name := range []string{"ndjson", "otlp", "grpc", "bulk", "text", "loki"} {
		expected[name] = batches * perBatch
		wg.Go(func() {
			for i := range batches {
				if e := post(name, i); e != nil {
					t.Errorf("%s request %d: %v", name, i, e)
					return
				}
			}
		})
	}
	for i, name := range []string{"tcp", "udp", "tls"} {
		expected[name] = syslogCount
		wg.Go(func() {
			if e := sendSyslog(name, address[ports[2+i]]); e != nil {
				t.Errorf("%s: %v", name, e)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	elapsed := time.Since(start)
	getCounts := func() map[string]int {
		body, _ := json.Marshal(queryInput{SQL: "SELECT service, count(*) AS n FROM logs GROUP BY service", Range: window{
			start.Add(-time.Minute).Format(time.RFC3339), time.Now().UTC().Add(time.Minute).Format(time.RFC3339)}})
		raw, err := call("/v1/query", read, "application/json", "", body)
		if err != nil {
			t.Fatal(err)
		}
		var out result
		if err = json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		got := map[string]int{}
		for _, row := range out.Rows {
			got[row[0].(string)] = int(row[1].(float64))
		}
		return got
	}
	counts := getCounts()
	for i := 0; i < 30 && (counts["tcp"] < syslogCount || counts["tls"] < syslogCount || counts["udp"] < syslogCount); i++ {
		time.Sleep(200 * time.Millisecond)
		counts = getCounts()
	}
	for name, want := range expected {
		if got := counts[name]; got != want {
			t.Errorf("%s received %d/%d, all: %v", name, got, want, counts)
		}
	}
	peak, err := strconv.Atoi(docker("exec", cid, "cat", "/sys/fs/cgroup/memory.peak"))
	if err != nil {
		t.Fatal(err)
	}
	events := docker("exec", cid, "cat", "/sys/fs/cgroup/memory.events")
	if !strings.Contains(events, "oom 0\n") || !strings.Contains(events, "oom_kill 0") {
		t.Fatal(events)
	}
	res, _ := json.Marshal(map[string]any{"cpu_max": strings.Join(limit[:2], " "), "memory_limit": 1 << 30, "memory_peak_including_cache": peak,
		"oom": false, "retries": retries.Load(), "seconds": elapsed.Seconds(), "received": counts, "batch_size": perBatch, "batches": batches, "syslog_sent_each": syslogCount})
	t.Log("mixed load", string(res))
}
