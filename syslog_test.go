package main

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// devices is a UDP socket that receives from many addresses.
type devices struct {
	net.PacketConn
	packets chan sysMessage
}

func (d devices) ReadFrom(b []byte) (int, net.Addr, error) {
	m, ok := <-d.packets
	if !ok {
		return 0, nil, net.ErrClosed
	}
	return copy(b, m.line), &net.UDPAddr{IP: net.ParseIP(m.ip), Port: 514}, nil
}

type syslogBench struct {
	*testing.T
	a    *application
	sink *syslogSink
}

func newSyslogBench(t *testing.T, rate int, services ...string) syslogBench {
	a, c := adminApp(t, testStore(t, t.TempDir()))
	key := c.request("POST", "keys", keySpec{Name: "syslog", Type: "write", Rate: rate, Services: services})["secret"].(string)
	t.Setenv("CAIRN_SYSLOG_TOKEN", key)
	sink, err := a.newSyslogSink(configuration{SyslogPeers: []string{"10.0.0.0/8"}})
	if err != nil {
		t.Fatal(err)
	}
	return syslogBench{t, a, sink}
}

func syslogLine(service string, n int) string {
	return fmt.Sprintf("<14>1 %s host %s - - - line-%d", time.Now().UTC().Format(time.RFC3339Nano), service, n)
}

func (b syslogBench) stored() (logs, distinct, commits int) {
	b.Helper()
	db := b.a.reader
	paths := []string{}
	for _, f := range b.a.files {
		paths = append(paths, b.a.path(f.Path))
	}
	if len(paths) == 0 {
		return
	}
	if err := db.QueryRow("SELECT count(*), count(DISTINCT message) FROM read_parquet(?)", paths).Scan(&logs, &distinct); err != nil {
		b.Fatal(err)
	}
	return logs, distinct, len(paths)
}

func TestSyslogKeepsUpWithManyDevices(t *testing.T) {
	b := newSyslogBench(t, 1000)
	const each, count = 50, 40
	conn := devices{packets: make(chan sysMessage)}
	var consumer sync.WaitGroup
	consumer.Go(func() { b.sink.consume(t.Context()) })
	go func() {
		for n := range each {
			for d := range count {
				conn.packets <- sysMessage{ip: fmt.Sprintf("10.0.0.%d", d+1), line: syslogLine("api", n*count+d)}
			}
			time.Sleep(20 * time.Millisecond)
		}
		close(conn.packets)
	}()
	b.sink.udp(conn)
	close(b.sink.queue)
	consumer.Wait()
	if logs, distinct, commits := b.stored(); logs != each*count || distinct != logs || commits > 20 || b.a.stats.rejected.Load() != 0 {
		t.Fatal("logs", logs, "distinct", distinct, "files", commits, "rejected", b.a.stats.rejected.Load())
	}
	var sources int
	if err := b.a.catalog.QueryRow("SELECT count(DISTINCT source_ip) FROM key_usage").Scan(&sources); err != nil || sources != count {
		t.Fatal("devices shown for the key:", sources, err)
	}
}

func TestSyslogWaitsForTheRateLimit(t *testing.T) {
	b := newSyslogBench(t, 60)
	for {
		if _, err := b.a.verify(b.sink.token, "write", "10.0.0.1"); err != nil {
			break
		}
	}
	b.sink.flush(t.Context(), []sysMessage{{ip: "10.0.0.1", line: syslogLine("api", 1)}, {ip: "10.0.0.2", line: syslogLine("api", 2)}})
	if logs, _, _ := b.stored(); logs != 2 || b.a.stats.rejected.Load() != 0 {
		t.Fatal("logs", logs, "rejected", b.a.stats.rejected.Load())
	}
	// A server that stops does not wait.
	for {
		if _, err := b.a.verify(b.sink.token, "write", "10.0.0.1"); err != nil {
			break
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	b.sink.flush(ctx, []sysMessage{{ip: "10.0.0.1", line: syslogLine("api", 3)}})
	if b.a.stats.rejected.Load() != 1 {
		t.Fatal("not counted", b.a.stats.rejected.Load())
	}
}

func TestSyslogDeviceDoesNotCostOthersTheirLogs(t *testing.T) {
	b := newSyslogBench(t, 1000, "api", "web")
	b.sink.flush(t.Context(), []sysMessage{
		{ip: "10.0.0.1", line: syslogLine("api", 1)}, {ip: "10.0.0.2", line: syslogLine("other", 2)}, {ip: "10.0.0.3", line: "\xff\xfe"},
		{ip: "10.0.0.4", line: syslogLine(strings.Repeat("x", 48), 3)}, {ip: "10.0.0.5", line: syslogLine("web", 4)},
	})
	if logs, _, _ := b.stored(); logs != 2 || b.a.stats.rejected.Load() != 3 {
		t.Fatal("logs", logs, "rejected", b.a.stats.rejected.Load())
	}
	// A revoked key is not tried again.
	b.sink.token = "cairn_w_unknown"
	b.sink.flush(t.Context(), []sysMessage{{ip: "10.0.0.1", line: syslogLine("api", 5)}})
	if b.a.stats.rejected.Load() != 4 {
		t.Fatal("rejected", b.a.stats.rejected.Load())
	}
}

func TestSyslogTakesManyConnections(t *testing.T) {
	b := newSyslogBench(t, 1000)
	b.sink.peers = nil // loopback
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	workers.Go(func() { b.sink.tcp(ctx, l) })
	const devices = 150
	for n := range devices {
		conn, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintln(conn, syslogLine("api", n))
		if n == 0 {
			fmt.Fprintln(conn, syslogLine("api", devices)+strings.Repeat(" long", syslogLimit/5))
			fmt.Fprintln(conn, syslogLine("api", devices+1))
		}
	}
	var got []sysMessage
	for len(got) < devices+2 {
		select {
		case m := <-b.sink.queue:
			got = append(got, m)
		case <-time.After(5 * time.Second):
			t.Fatal("received", len(got))
		}
	}
	cancel()
	l.Close()
	workers.Wait()
	b.sink.flush(t.Context(), got)
	if logs, _, _ := b.stored(); logs != devices+2 || b.a.stats.rejected.Load() != 0 {
		t.Fatal("logs", logs, "rejected", b.a.stats.rejected.Load())
	}
	var cut int
	for _, m := range got {
		if m.bytes > syslogLimit {
			cut++
		}
	}
	if cut != 1 {
		t.Fatal("long messages marked:", cut)
	}
}
