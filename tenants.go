package main

import (
	"database/sql"
	"log/slog"
	"net/http"
	"time"
)

type tenantRecord struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	// Stripe has not been told yet; it is tried again every minute.
	BillingPending bool `json:"billing_pending,omitempty"`
}

func (a *application) tenants(_ http.ResponseWriter, r *http.Request) (any, error) {
	p := identity(r.Context())
	query, args := "SELECT id,name,status,created_at FROM tenants ORDER BY created_at,id", []any{}
	if !p.PlatformAdmin {
		query, args = "SELECT id,name,status,created_at FROM tenants WHERE id=? ORDER BY created_at,id", []any{p.TenantID}
	}
	rows, err := a.catalog.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []tenantRecord{}
	for rows.Next() {
		var t tenantRecord
		var ms int64
		if err := rows.Scan(&t.ID, &t.Name, &t.Status, &ms); err != nil {
			return nil, err
		}
		t.CreatedAt = time.UnixMilli(ms).UTC()
		out = append(out, t)
	}
	return map[string]any{"items": out}, rows.Err()
}

func (a *application) createTenant(_ http.ResponseWriter, r *http.Request) (any, error) {
	if p := identity(r.Context()); !p.PlatformAdmin {
		return nil, forbidden()
	}
	var in tenantRecord
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if !validTitle(in.Name, 200) {
		return nil, badTitle(200)
	}
	if !validName(in.ID, 100) || in.Status != "active" && in.Status != "suspended" {
		return nil, invalid("Invalid tenant")
	}
	now := time.Now().UTC()
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO tenants(id,name,status,created_at) VALUES(?,?,?,?)", in.ID, in.Name, in.Status, now.UnixMilli()); err != nil {
			return conflict(err, "Tenant")
		}
		if _, err := tx.Exec("INSERT INTO tenant_quotas(tenant_id,updated_at) VALUES(?,?)", in.ID, now.UnixMilli()); err != nil {
			return err
		}
		return logAction(tx, identity(r.Context()), "tenant_create", in.ID, in.Name)
	})
	in.CreatedAt = now
	return in, err
}

func (a *application) updateTenant(_ http.ResponseWriter, r *http.Request) (any, error) {
	if p := identity(r.Context()); !p.PlatformAdmin {
		return nil, forbidden()
	}
	var in struct {
		Status string `json:"status"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if in.Status != "active" && in.Status != "suspended" {
		return nil, invalid("Status must be active or suspended")
	}
	id := r.PathValue("id")
	var out tenantRecord
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		var ms int64
		var status string
		if err := tx.QueryRow("SELECT name,created_at,status FROM tenants WHERE id=?", id).Scan(&out.Name, &ms, &status); err != nil {
			return err
		}
		if status == "closing" || status == "closed" {
			return failure(409, "ORGANISATION_CLOSED", "A closed organisation cannot be changed here", "Its owner can undo the closure within the grace period.")
		}
		if _, err := tx.Exec("UPDATE tenants SET status=? WHERE id=?", in.Status, id); err != nil {
			return err
		}
		out.ID, out.Status, out.CreatedAt = id, in.Status, time.UnixMilli(ms).UTC()
		return logAction(tx, identity(r.Context()), "tenant_status_update", id, in.Status)
	})
	if err != nil {
		return nil, err
	}
	// The status must change even while the payment service is down.
	if err := a.syncCollection(); err != nil {
		slog.Error("payment collection not yet changed in Stripe", "error", err)
		out.BillingPending = true
	}
	return out, nil
}
