package main

import (
	"database/sql"
	"fmt"
	"time"
)

type leaseToken struct {
	Owner string
	Epoch int64
}

type leaseStore interface {
	Acquire() (leaseToken, error)
	Heartbeat(leaseToken) error
}

type sqliteLeaseStore struct{ db *sql.DB }

func (l sqliteLeaseStore) Acquire() (leaseToken, error) {
	token := leaseToken{Owner: newID("writer")}
	now := time.Now().UnixMilli()
	err := inTx(l.db, func(tx *sql.Tx) error {
		if err := tx.QueryRow("SELECT epoch FROM writer_leases WHERE id=1").Scan(&token.Epoch); err != nil {
			return err
		}
		token.Epoch++
		_, err := tx.Exec("UPDATE writer_leases SET epoch=?,owner=?,acquired_at=?,heartbeat_at=? WHERE id=1", token.Epoch, token.Owner, now, now)
		return err
	})
	return token, err
}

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
