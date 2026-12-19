package main

import (
	"database/sql"
	"net/http"
	"time"
)

type tenantMember struct {
	Subject   string    `json:"subject"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

func (a *application) members(_ http.ResponseWriter, r *http.Request) (any, error) {
	rows, err := a.catalog.Query("SELECT subject,role,created_at FROM tenant_memberships WHERE tenant_id=? ORDER BY subject", identity(r.Context()).TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []tenantMember{}
	for rows.Next() {
		var m tenantMember
		var ms int64
		if err := rows.Scan(&m.Subject, &m.Role, &ms); err != nil {
			return nil, err
		}
		m.CreatedAt = time.UnixMilli(ms).UTC()
		out = append(out, m)
	}
	return map[string]any{"items": out}, rows.Err()
}

func (a *application) addMember(_ http.ResponseWriter, r *http.Request) (any, error) {
	if p := identity(r.Context()); p.Type != "admin" && p.Type != "owner" {
		return nil, forbidden()
	}
	var in tenantMember
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if !validName(in.Subject, 200) || in.Role != "owner" && in.Role != "admin" && in.Role != "operator" && in.Role != "viewer" {
		return nil, invalid("Invalid tenant member")
	}
	tenant := identity(r.Context()).TenantID
	now := time.Now().UTC()
	err := inTx(a.catalog, func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO tenant_memberships(tenant_id,subject,role,created_at) VALUES(?,?,?,?) ON CONFLICT(tenant_id,subject) DO UPDATE SET role=excluded.role", tenant, in.Subject, in.Role, now.UnixMilli())
		if err != nil {
			return conflict(err, "Tenant member")
		}
		return logAction(tx, identity(r.Context()), "tenant_member_update", in.Subject, in.Role)
	})
	in.CreatedAt = now
	return in, err
}
