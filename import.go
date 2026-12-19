package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/minio/minio-go/v7"
)

type inputObject struct {
	key, suffix, etag string
	size              int64
}

func inputSuffix(name string) string {
	ext := filepath.Ext(name)
	if ext == ".parquet" {
		return ext
	}
	compression := ""
	if slices.Contains([]string{".gz", ".zst", ".zstd"}, ext) {
		compression = ext
		ext = filepath.Ext(strings.TrimSuffix(name, ext))
	}
	if !slices.Contains([]string{".ndjson", ".jsonl", ".log", ".txt"}, ext) {
		return ""
	}
	return ext + compression
}

func uploadPrefix(ctx context.Context, b *s3Bucket, base, service, format, id string, plain, dry bool) error {
	var inputs []inputObject
	var bytes int64
	if b.config.Prefix == "" {
		return errors.New("empty import prefix")
	}
	err := b.list(ctx, func(key string, size int64, etag string) error {
		if strings.HasPrefix(key, "_cairn/") || archivedName.MatchString(filepath.Base(key)) {
			return errors.New("Cairn archive found under import prefix: use restore or rebuild")
		}
		suffix := inputSuffix(key)
		if suffix == "" || size == 0 {
			return nil
		}
		if len(inputs) >= 10000 || size > 1<<30 || size < 0 || etag == "" {
			return errors.New("split imports into prefixes of at most 10000 files of at most 1 GiB each, each with an ETag")
		}
		inputs = append(inputs, inputObject{key, suffix, etag, size})
		bytes += size
		return nil
	})
	if err != nil {
		return err
	}
	if len(inputs) == 0 {
		return errors.New("no eligible inputs in this prefix")
	}
	if dry {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"file_count": len(inputs), "bytes": bytes, "dry_run": true})
	}
	for _, o := range inputs {
		if err = uploadObject(ctx, b, o, base, service, format, id, plain); err != nil {
			return fmt.Errorf("import %q: %w", o.key, err)
		}
	}
	return nil
}

func uploadObject(ctx context.Context, b *s3Bucket, o inputObject, base, service, format, id string, plain bool) error {
	opts := minio.GetObjectOptions{}
	if err := opts.SetMatchETag(o.etag); err != nil {
		return err
	}
	remote, err := b.client.GetObject(ctx, b.config.Bucket, b.key(o.key), opts)
	if err != nil {
		return err
	}
	defer remote.Close()
	f, err := os.CreateTemp("", "cairn-import-*"+o.suffix)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	n, err := io.Copy(f, io.LimitReader(remote, o.size+1))
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if n != o.size {
		return errors.New("remote object changed or was truncated")
	}
	importID := strings.Join([]string{id, b.config.Endpoint, b.config.Bucket, b.key(o.key), o.etag}, "|")
	return uploadOne(ctx, f.Name(), base, service, format, importID, plain)
}
