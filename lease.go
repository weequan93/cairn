package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type leaseToken struct {
	Owner string
	Epoch int64
}

type leaseStore interface {
	Acquire() (leaseToken, error)
	Heartbeat(leaseToken) error
	Release(leaseToken) error
}

type sqliteLeaseStore struct {
	db          *sql.DB
	allowActive bool
}

type fileLeaseStore struct{ path string }
type fileLeaseState struct {
	Epoch     int64  `json:"epoch"`
	Owner     string `json:"owner"`
	Heartbeat int64  `json:"heartbeat_at"`
}

func (l fileLeaseStore) withLock(fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(l.path), 0700); err != nil {
		return err
	}
	lock := l.path + ".lock"
	for i := 0; i < 2; i++ {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			_ = f.Close()
			stop := make(chan struct{})
			defer func() { close(stop); _ = os.Remove(lock) }()
			go func() {
				ticker := time.NewTicker(leaseTTL / 3)
				defer ticker.Stop()
				for {
					select {
					case <-ticker.C:
						_ = os.Chtimes(lock, time.Now(), time.Now())
					case <-stop:
						return
					}
				}
			}()
			return fn()
		}
		if !os.IsExist(err) {
			return err
		}
		info, statErr := os.Stat(lock)
		if statErr != nil || time.Since(info.ModTime()) < leaseTTL {
			return fmt.Errorf("shared writer lease is busy")
		}
		_ = os.Remove(lock)
	}
	return fmt.Errorf("shared writer lease is busy")
}
func (l fileLeaseStore) read() (fileLeaseState, error) {
	raw, err := os.ReadFile(l.path)
	if os.IsNotExist(err) {
		return fileLeaseState{}, nil
	}
	if err != nil {
		return fileLeaseState{}, err
	}
	var state fileLeaseState
	if err := json.Unmarshal(raw, &state); err != nil {
		return fileLeaseState{}, err
	}
	if state.Epoch < 0 || (state.Owner != "" && state.Epoch == 0) || (state.Owner == "" && state.Heartbeat != 0) {
		return fileLeaseState{}, errors.New("invalid shared writer lease state")
	}
	if state.Owner != "" && time.Until(time.UnixMilli(state.Heartbeat)) > leaseTTL {
		return fileLeaseState{}, errors.New("shared writer lease heartbeat is too far in the future")
	}
	return state, nil
}
func (l fileLeaseStore) write(state fileLeaseState) error {
	tmp := l.path + ".tmp-" + newID("lease")
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err = os.WriteFile(tmp, raw, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, l.path)
}
func (l fileLeaseStore) Acquire() (leaseToken, error) {
	token := leaseToken{Owner: newID("writer")}
	err := l.withLock(func() error {
		state, err := l.read()
		if err != nil {
			return err
		}
		if state.Owner != "" && time.Since(time.UnixMilli(state.Heartbeat)) < leaseTTL {
			return fmt.Errorf("shared writer lease is active")
		}
		token.Epoch = state.Epoch + 1
		return l.write(fileLeaseState{Epoch: token.Epoch, Owner: token.Owner, Heartbeat: time.Now().UnixMilli()})
	})
	return token, err
}
func (l fileLeaseStore) Heartbeat(token leaseToken) error {
	return l.withLock(func() error {
		state, err := l.read()
		if err != nil {
			return err
		}
		if state.Owner != token.Owner || state.Epoch != token.Epoch {
			return fmt.Errorf("writer lease lost: expected %s/%d, found %s/%d", token.Owner, token.Epoch, state.Owner, state.Epoch)
		}
		state.Heartbeat = time.Now().UnixMilli()
		return l.write(state)
	})
}
func (l fileLeaseStore) Release(token leaseToken) error {
	return l.withLock(func() error {
		state, err := l.read()
		if err != nil {
			return err
		}
		if state.Owner != token.Owner || state.Epoch != token.Epoch {
			return fmt.Errorf("writer lease release rejected")
		}
		state.Owner, state.Heartbeat = "", 0
		return l.write(state)
	})
}

func (l sqliteLeaseStore) Acquire() (leaseToken, error) {
	token := leaseToken{Owner: newID("writer")}
	now := time.Now().UnixMilli()
	err := inTx(l.db, func(tx *sql.Tx) error {
		var owner string
		var heartbeat int64
		if err := tx.QueryRow("SELECT epoch,owner,heartbeat_at FROM writer_leases WHERE id=1").Scan(&token.Epoch, &owner, &heartbeat); err != nil {
			return err
		}
		if !l.allowActive && owner != "" && time.Since(time.UnixMilli(heartbeat)) < leaseTTL {
			return fmt.Errorf("writer lease is active")
		}
		token.Epoch++
		_, err := tx.Exec("UPDATE writer_leases SET epoch=?,owner=?,acquired_at=?,heartbeat_at=? WHERE id=1", token.Epoch, token.Owner, now, now)
		return err
	})
	return token, err
}

const leaseTTL = 15 * time.Second

func (l sqliteLeaseStore) Heartbeat(token leaseToken) error {
	var owner string
	var epoch int64
	if err := l.db.QueryRow("SELECT owner,epoch FROM writer_leases WHERE id=1").Scan(&owner, &epoch); err != nil {
		return err
	}
	if owner != token.Owner || epoch != token.Epoch {
		return fmt.Errorf("writer lease lost: expected %s/%d, found %s/%d", token.Owner, token.Epoch, owner, epoch)
	}
	result, err := l.db.Exec("UPDATE writer_leases SET heartbeat_at=? WHERE id=1 AND owner=? AND epoch=?", time.Now().UnixMilli(), token.Owner, token.Epoch)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return fmt.Errorf("writer lease heartbeat rejected")
	}
	return nil
}

func (l sqliteLeaseStore) Release(token leaseToken) error {
	result, err := l.db.Exec("UPDATE writer_leases SET owner='',heartbeat_at=0 WHERE id=1 AND owner=? AND epoch=?", token.Owner, token.Epoch)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return fmt.Errorf("writer lease release rejected")
	}
	return nil
}
