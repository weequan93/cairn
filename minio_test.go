package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
)

// The optional integration test owns the entire MinIO process and bucket.
// It never uses an operator's credentials, bucket or data directory.
func TestMinIO(t *testing.T) {
	binary := os.Getenv("CAIRN_TEST_MINIO_BINARY")
	if binary == "" {
		t.Skip("set CAIRN_TEST_MINIO_BINARY to a local MinIO executable")
	}
	binary, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	port, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := port.Addr().String()
	port.Close()
	dir := t.TempDir()
	key, password := "cairn-test", randomText(32)
	var cmd *exec.Cmd
	startMinIO := func() {
		cmd = exec.CommandContext(ctx, binary, "server", "--address", addr, filepath.Join(dir, "bucket"))
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + dir, "MINIO_ROOT_USER=" + key, "MINIO_ROOT_PASSWORD=" + password, "MINIO_BROWSER=off", "MINIO_UPDATE=off"}
		cmd.Stderr = os.Stderr
		cmd.Stdout = io.Discard
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
	}
	stopMinIO := func() {
		if cmd.Process != nil && cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}
	startMinIO()
	defer stopMinIO()
	b, err := newBucket(archiveConfig{Type: "minio", Endpoint: "http://" + addr, Bucket: "cairn-test", Prefix: "logs"}, key, password, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		err = b.client.MakeBucket(ctx, b.config.Bucket, minio.MakeBucketOptions{})
		if err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Run("OutageBetweenBlobAndParquet", func(t *testing.T) {
		remote := *b
		remote.config.Prefix = "outage"
		dir := t.TempDir()
		interrupted := &interruptBucket{&remote, stopMinIO}
		store, err := openUsing(dir, remote.config, interrupted)
		if err != nil {
			t.Fatal(err)
		}
		defer store.close()
		row := event{ID: "outage", Service: "orders", Timestamp: time.Now().UTC().Truncate(time.Second), Message: strings.Repeat("data", 3000), Attributes: "{}"}
		input := batch{events: []event{row}}
		if _, err := store.ingest(input, "outage"); err != nil {
			t.Fatal(err)
		}
		if len(store.files) != 1 || len(store.files[0].Blobs) != 1 {
			t.Fatal("expected one sidecar")
		}
		short, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := store.uploadPending(short, 0); err == nil || interrupted.stop != nil || store.files[0].UploadedAt != 0 {
			t.Fatal("interrupted upload was acknowledged", err)
		}
		if entries, err := os.ReadDir(store.path("pending")); err != nil || len(entries) != 1 {
			t.Fatal("missing pending WAL", err)
		}
		store.close()
		startMinIO()
		for {
			if ok, err := remote.client.BucketExists(ctx, remote.config.Bucket); err == nil && ok {
				break
			}
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			time.Sleep(100 * time.Millisecond)
		}
		reopened, err := openUsing(dir, remote.config, &remote)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.close()
		if err := reopened.uploadPending(ctx, 0); err != nil {
			t.Fatal(err)
		}
		if entries, err := os.ReadDir(reopened.path("pending")); err != nil || len(entries) != 0 {
			t.Fatal("WAL still pending", err)
		}
		if receipt, err := reopened.ingest(input, "outage"); err != nil || receipt.Duplicates != 1 {
			t.Fatal(receipt, err)
		}
		if err := reopened.evictCold(time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		assertRecoveredPayload(t, reopened, row)
	})
	s, err := openUsing(t.TempDir(), b.config, b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if other, openErr := openUsing(t.TempDir(), b.config, b); !errors.Is(openErr, errArchiveInUse) {
		if other != nil {
			other.close()
		}
		t.Fatal("archive claimed twice", openErr)
	}
	var owner string
	if err = s.setting("archive_owner", &owner); err != nil {
		t.Fatal(err)
	}
	if err = b.bind(ctx, owner, false); err != nil {
		t.Fatal("lost ack retry failed", err)
	}
	if err = s.verifyArchive(ctx); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	message := strings.Repeat("冷数据", 2000)
	for i := range 5 {
		e := event{ID: fmt.Sprintf("event%d", i), Service: "checkout/v1", Level: "INFO", Timestamp: start.Add(time.Duration(i) * time.Second), Message: message, Attributes: "{}"}
		if _, err = s.ingest(batch{events: []event{e}}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.uploadPending(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err = s.maintenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	if len(s.files) != 1 || s.files[0].UploadedAt == 0 {
		t.Fatal("expected one uploaded compacted partition")
	}
	if _, err = os.Stat(s.path(s.files[0].Path)); !os.IsNotExist(err) {
		t.Fatal("hot copy not evicted", err)
	}
	s.close()
	dest := t.TempDir()
	if err = restoreCatalog(ctx, dest, b); err != nil {
		t.Fatal(err)
	}
	t.Run("VerifyRestoredCatalog", func(t *testing.T) {
		for _, name := range []string{"CONFIG", "S3_ACCESS_KEY_FILE", "S3_SECRET_KEY_FILE", "S3_SESSION_TOKEN", "S3_SESSION_TOKEN_FILE"} {
			t.Setenv("CAIRN_"+name, "")
		}
		t.Setenv("CAIRN_S3_ACCESS_KEY", key)
		t.Setenv("CAIRN_S3_SECRET_KEY", password)
		t.Setenv("CAIRN_S3_TYPE", "minio")
		t.Setenv("CAIRN_S3_ENDPOINT", "http://"+addr)
		t.Setenv("CAIRN_S3_BUCKET", b.config.Bucket)
		t.Setenv("CAIRN_S3_PREFIX", b.config.Prefix)
		t.Setenv("CAIRN_S3_REGION", b.config.Region)
		if err := runCommand(t.Context(), []string{"verify", "-data", dest}); err != nil {
			t.Fatal(err)
		}
	})
	restored, err := openUsing(dest, b.config, b)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.close()
	out, issue := restored.run(ctx, "test", payloadInput{ID: "event3"})
	if issue != nil || out.(map[string]string)["message"] != message {
		t.Fatal("cold lookup after restore failed", issue)
	}
	if restored.disk.misses.Load() != 2 {
		t.Fatal("expected parquet plus one blob")
	}
	if err = restored.maintenance(ctx, false); err != nil {
		t.Fatal(err)
	}
	restored.close()
	var files bytes.Buffer
	if err = rebuild(ctx, configuration{}, b, &files); err != nil || strings.Count(files.String(), ".parquet") != 1 {
		t.Fatal(err, files.String())
	}
	cfg := configuration{Output: t.TempDir(), Selection: filepath.Join(t.TempDir(), "files")}
	if err = persist(cfg.Selection, files.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err = rebuild(ctx, cfg, b, io.Discard); err != nil {
		t.Fatal(err)
	}
	assertRecoveredPayload(t, testStore(t, cfg.Output), event{ID: "event3", Message: message})
	ranges := *b
	ranges.config.Prefix = "ranged"
	colStore, err := openUsing(t.TempDir(), ranges.config, &ranges)
	if err != nil {
		t.Fatal(err)
	}
	defer colStore.close()
	span := rangeDataset(t, colStore)
	if err = colStore.maintenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	count := runQuery(t, colStore, queryInput{SQL: "SELECT count(*) FROM logs", Range: *span})
	if count.Rows[0][0] != int64(1850) || colStore.disk.downloaded.Load() != uint64(count.Bytes) || count.Bytes > colStore.files[0].Bytes/2 {
		t.Fatal(count)
	}
	t.Logf("MinIO fetched %d / %d bytes", colStore.disk.downloaded.Load(), colStore.files[0].Bytes)
	t.Run("PackedPayloads", func(t *testing.T) {
		packed := *b
		packed.config.Prefix = "payloads"
		exercisePackedPayloads(t, packed.config, &packed)
	})
	t.Run("GroupedArchive", func(t *testing.T) {
		grouped := *b
		grouped.config.Prefix = "grouped"
		exerciseGroupedArchive(t, grouped.config, &grouped)
	})
	t.Run("DeleteWhileOffline", func(t *testing.T) {
		cleanup := *b
		cleanup.config.Prefix = "compliance"
		exerciseRemoteDeletion(t, cleanup.config, &cleanup)
	})
	incoming := *b
	incoming.config.Prefix = "imports"
	sink := testStore(t, t.TempDir())
	srv := httptest.NewServer(sink.handler("write", "read"))
	defer srv.Close()
	t.Setenv("CAIRN_WRITE_TOKEN", "write")
	t.Setenv("CAIRN_WRITE_TOKEN_FILE", "")
	t.Setenv("CAIRN_S3_ACCESS_KEY", key)
	t.Setenv("CAIRN_S3_SECRET_KEY", password)
	for _, name := range []string{"CAIRN_S3_ACCESS_KEY_FILE", "CAIRN_S3_SECRET_KEY_FILE", "CAIRN_S3_SESSION_TOKEN", "CAIRN_S3_SESSION_TOKEN_FILE"} {
		t.Setenv(name, "")
	}
	var zipped bytes.Buffer
	zip := gzip.NewWriter(&zipped)
	fmt.Fprintln(zip, `{"timestamp":"2002-02-02T00:00:00Z","message":"historical input"}`)
	if err = zip.Close(); err != nil {
		t.Fatal(err)
	}
	if err = incoming.put(ctx, "old/one.ndjson.gz", &zipped, int64(zipped.Len())); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "sample.parquet")
	if _, err = sink.writer.Exec("COPY (SELECT 'from parquet' AS message, TIMESTAMP '2002-02-02 00:00:01' AS timestamp) TO " + quote(path) + " (FORMAT PARQUET)"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = incoming.put(ctx, "old/two.parquet", bytes.NewReader(raw), int64(len(raw))); err != nil {
		t.Fatal(err)
	}
	opts := []string{"-url", srv.URL, "-service", "history", "-s3-type", "minio", "-s3-endpoint", "http://" + addr}
	for i := range 3 {
		args := append([]string{}, opts...)
		if i == 0 {
			args = append(args, "-dry-run")
		}
		if err = uploadCommand(ctx, append(args, "s3://cairn-test/imports/")); err != nil {
			t.Fatal(err)
		}
		if i == 0 && len(sink.files) > 0 {
			t.Fatal("dry run wrote logs")
		}
	}
	q := queryInput{SQL: "SELECT message FROM logs WHERE service = 'history' ORDER BY timestamp", Range: window{"2002-02-02T00:00:00Z", "2002-02-03T00:00:00Z"}}
	if r := runQuery(t, sink, q); r.Count != 2 || r.Rows[0][0] != "historical input" || r.Rows[1][0] != "from parquet" {
		t.Fatal(r)
	}
	if err = uploadCommand(ctx, append(opts, "s3://cairn-test/logs/")); err == nil {
		t.Fatal("accepted a live archive as input")
	}
}

// Interrupt the real object store immediately after it acknowledges the first blob.
type interruptBucket struct {
	*s3Bucket
	stop func()
}

func (b *interruptBucket) put(ctx context.Context, key string, r io.Reader, size int64) error {
	err := b.s3Bucket.put(ctx, key, r, size)
	if err == nil && b.stop != nil && strings.HasPrefix(key, "_cairn/blobs/") {
		b.stop()
		b.stop = nil
	}
	return err
}
