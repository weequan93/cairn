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
	Release(leaseToken) error
}

type sqliteLeaseStore struct {
	db          *sql.DB
	allowActive bool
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
