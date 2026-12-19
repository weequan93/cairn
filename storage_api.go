package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type storageStatus struct {
	archiveConfig
	Mirrored   bool         `json:"wal_mirrored"`
	MirrorOK   bool         `json:"wal_mirror_ready"`
	WALBytes   int64        `json:"wal_bytes"`
	WALCount   int          `json:"wal_count"`
	DiskBytes  int64        `json:"disk_bytes"`
	Volume     *volumeUsage `json:"volume,omitempty"`
	HotBytes   int64        `json:"hot_bytes"`
	Pending    int          `json:"pending_uploads"`
	LastUpload *time.Time   `json:"last_upload_at"`
	Failures   uint64       `json:"upload_failures"`
	Connected  bool         `json:"connected"`
}

type volumeUsage struct {
	Total uint64 `json:"total_bytes"`
	Used  uint64 `json:"used_bytes"`
	Free  uint64 `json:"available_bytes"`
}

// Directory usage and filesystem capacity answer different questions.
// Reserved blocks are excluded from the space available to the service.
func diskSpace(root string) *volumeUsage {
	var stat unix.Statfs_t
	if unix.Statfs(root, &stat) != nil || stat.Bsize <= 0 || stat.Blocks == 0 || stat.Bfree > stat.Blocks {
		return nil
	}
	unit := uint64(stat.Bsize)
	return &volumeUsage{Total: uint64(stat.Blocks) * unit, Used: uint64(stat.Blocks-stat.Bfree) * unit, Free: uint64(stat.Bavail) * unit}
}

func (s *store) backlog() (int64, int, error) {
	count := 0
	size := int64(0)
	if info, err := os.Stat(s.path("wal.zst")); err == nil {
		size += info.Size()
		count++
	} else if !os.IsNotExist(err) {
		return 0, 0, err
	}
	entries, err := os.ReadDir(s.path("pending"))
	if err != nil && !os.IsNotExist(err) {
		return 0, 0, err
	}
	for _, d := range entries {
		if !strings.HasSuffix(d.Name(), ".zst") {
			continue
		}
		info, err := d.Info()
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return 0, 0, err
		}
		size += info.Size()
		count++
	}
	return size, count, nil
}

func (a *application) storageInfo(_ http.ResponseWriter, r *http.Request) (any, error) {
	st := storageStatus{archiveConfig: a.disk.config, LastUpload: timestamp(a.disk.uploaded.Load()), Failures: a.disk.failures.Load(), Connected: a.disk.remoteOK.Load()}
	st.Volume = diskSpace(a.root)
	st.Mirrored = a.mirror != nil
	st.MirrorOK = st.Mirrored && a.mirror.available() == nil
	var err error
	if st.WALBytes, st.WALCount, err = a.backlog(); err != nil {
		return nil, err
	}
	if a.disk.remote != nil {
		a.mu.RLock()
		for _, p := range a.files {
			if p.UploadedAt == 0 {
				st.Pending++
			}
		}
		a.mu.RUnlock()
	}
	err = filepath.WalkDir(a.root, func(path string, d os.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if err = r.Context().Err(); err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		st.DiskBytes += info.Size()
		if strings.HasSuffix(path, ".parquet") || strings.HasSuffix(path, ".json.zst") || strings.HasSuffix(path, packSuffix) {
			st.HotBytes += info.Size()
		}
		return nil
	})
	return st, err
}

func (s *store) writable(ctx context.Context) error {
	if err := s.catalog.PingContext(ctx); err != nil {
		return err
	}
	if s.mirror != nil {
		if err := s.mirror.available(); err != nil {
			return err
		}
		if err := probeDisk(s.mirror.dir); err != nil {
			return err
		}
	}
	return probeDisk(s.root)
}
func probeDisk(dir string) error {
	f, err := os.CreateTemp(dir, ".write-probe-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write([]byte("cairn"))
	return errors.Join(err, f.Sync(), f.Close())
}

func (s *store) verifyArchive(ctx context.Context) error {
	b := s.disk.remote
	if b == nil {
		return nil
	}
	if err := b.check(ctx); err != nil {
		return err
	}
	key := "_cairn/checks/" + randomText(16)
	body := []byte("cairn:" + randomText(24))
	if err := b.put(ctx, key, bytes.NewReader(body), int64(len(body))); err != nil {
		return err
	}
	var data bytes.Buffer
	err := readRanges(ctx, b, key, int64(len(body)), &data)
	if e := b.remove(ctx, key); e != nil && err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(data.Bytes(), body) {
		return errors.New("storage verification mismatch")
	}
	return nil
}

func (a *application) testStorage(_ http.ResponseWriter, r *http.Request) (any, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	var issue *problem
	if err := a.writable(ctx); err != nil {
		// Don't change the last known remote status when we couldn't test it.
		if a.disk.remote == nil {
			a.disk.remoteOK.Store(false)
		}
		issue = &problem{"DISK", "Local storage is not writable", "Check the data and WAL directories, disk capacity and permissions."}
	} else {
		err := a.verifyArchive(ctx)
		a.disk.remoteOK.Store(err == nil)
		if err != nil {
			issue = archiveProblem(err)
		}
	}
	detail := "success=true"
	if issue != nil {
		detail = "success=false code=" + issue.Code
	}
	if err := logAction(a.catalog, identity(ctx), "storage_test", a.disk.config.Type, detail); err != nil {
		if issue == nil {
			return nil, err
		}
		// A full local disk can also prevent the audit insert. Preserve the
		// diagnostic for the operator and record the failure in the server log.
		slog.Error("could not audit failed storage test", "actor", identity(ctx).ID, "code", issue.Code, "error", err)
	}
	if issue != nil {
		return nil, &apiError{503, *issue}
	}
	return map[string]bool{"ok": true}, nil
}

func (a *application) updatePrice(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Price *float64 `json:"price_per_gb"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if in.Price == nil || *in.Price < 0 || *in.Price > 10000 {
		return nil, invalid("Enter a nonnegative price per GB per month")
	}
	return in, inTx(a.catalog, func(tx *sql.Tx) error {
		if err := setSetting(tx, "price", *in.Price); err != nil {
			return err
		}
		return logAction(tx, identity(r.Context()), "storage_price", "usage", fmt.Sprintf("%.8g per GB per month", *in.Price))
	})
}
