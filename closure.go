package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"time"
)

// Closing an organisation stops all access at once. Its owners may undo that
// for closureGrace; afterwards the data is removed and a record remains.
const closureGrace = 7 * day

// The catalog tables that hold a customer's data. usage_events stays: it is
// quantities only and is what past invoices are checked against.
var closedTables = []string{"alert_mails", "alert_deliveries", "alert_events", "alert_rules", "deletion_files", "deletions",
	"parser_traffic", "recent_by_tenant", "parser_versions", "parsers", "key_usage", "traffic", "api_keys", "sources", "segments",
	"tenant_quotas", "notices", "subscriptions", "invitations", "console_sessions", "audit_log"}

// alreadyCancelling asks Stripe whether the customer had ended the subscription
// themself. The local copy can be behind.
func (a *application) alreadyCancelling(tenant string) (bool, error) {
	s, _, err := loadSubscription(a.catalog, tenant)
	if err != nil || s.ID == "" || !running(s.Status) || !a.options.Stripe.enabled() {
		return false, err
	}
	var remote struct {
		CancelAtPeriodEnd bool  `json:"cancel_at_period_end"`
		CancelAt          int64 `json:"cancel_at"`
	}
	err = a.unlessMissing(tenant, s.ID, a.stripe(http.MethodGet, "/v1/subscriptions/"+url.PathEscape(s.ID), nil, &remote))
	return remote.CancelAtPeriodEnd || remote.CancelAt > 0, err
}

// setSubscriptionCancel stops or resumes renewal of a running subscription.
func (a *application) setSubscriptionCancel(tenant string, cancel bool) error {
	s, _, err := loadSubscription(a.catalog, tenant)
	if err != nil || s.ID == "" || !running(s.Status) || !a.options.Stripe.enabled() {
		return err
	}
	form := url.Values{"cancel_at_period_end": {"false"}}
	if cancel {
		form.Set("cancel_at_period_end", "true")
	}
	var out struct{}
	return a.unlessMissing(tenant, s.ID, a.stripe(http.MethodPost, "/v1/subscriptions/"+url.PathEscape(s.ID), form, &out))
}

// unlessMissing lets an organisation close although Stripe does not know its
// subscription: there is nothing to cancel there. It may belong to another
// Stripe account, which only the operator can look into.
func (a *application) unlessMissing(tenant, id string, err error) error {
	if errors.Is(err, errStripeMissing) {
		slog.Error("Stripe does not know this subscription; if it is in another account, cancel it there by hand", "tenant", tenant, "subscription", id)
		return nil
	}
	return err
}

// endSubscription cancels at once, so a removed organisation is never billed.
func (a *application) endSubscription(tenant string) error {
	s, _, err := loadSubscription(a.catalog, tenant)
	if err != nil || s.ID == "" {
		return err
	}
	if !a.options.Stripe.enabled() {
		if running(s.Status) {
			slog.Error("cancel this subscription in Stripe by hand", "tenant", tenant, "subscription", s.ID)
		}
		return nil
	}
	var remote struct{ Status string }
	path := "/v1/subscriptions/" + url.PathEscape(s.ID)
	if err := a.unlessMissing(tenant, s.ID, a.stripe(http.MethodGet, path, nil, &remote)); err != nil {
		return err
	}
	if !running(remote.Status) {
		return nil
	}
	return a.unlessMissing(tenant, s.ID, a.stripe(http.MethodDelete, path, nil, &remote))
}

func (a *application) closeOrganisation(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Confirm string `json:"confirm"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	p := identity(r.Context())
	tenant := tenantOrDefault(p.TenantID)
	if tenant == "tenant_default" || localAccount(p) {
		return nil, failure(409, "NOT_CLOSABLE", "This organisation belongs to the operator", "Contact the operator.")
	}
	var name string
	if err := a.catalog.QueryRow("SELECT name FROM tenants WHERE id=?", tenant).Scan(&name); err != nil {
		return nil, err
	}
	if in.Confirm != name {
		return nil, invalid("Type the organisation name to confirm")
	}
	// First, so that a payment service failure cannot leave a closed
	// organisation that keeps being billed.
	release, err := a.holdCheckout(tenant)
	if err != nil {
		return nil, err
	}
	defer release()
	if _, err := a.endCheckout(tenant); err != nil {
		return nil, err
	}
	cancelled, err := a.alreadyCancelling(tenant)
	if err != nil {
		return nil, err
	}
	if !cancelled {
		if err := a.setSubscriptionCancel(tenant, true); err != nil {
			return nil, err
		}
	}
	now := time.Now()
	err = inTx(a.catalog, func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO closures(tenant_id,requested_by,requested_at,purge_after,was_cancelled,was_suspended) SELECT id,?,?,?,?,status='suspended' FROM tenants WHERE id=?", p.ID, now.UnixMilli(), now.Add(closureGrace).UnixMilli(), cancelled, tenant); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE tenants SET status='closing' WHERE id=?", tenant); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE invitations SET revoked_at=? WHERE tenant_id=? AND accepted_at=0 AND revoked_at=0", now.UnixMilli(), tenant); err != nil {
			return err
		}
		return logAction(tx, p, "organisation_close", tenant, name)
	})
	if err != nil {
		return nil, err
	}
	a.sessionMu.Lock()
	for key, sess := range a.sessions {
		if sess.tenant == tenant {
			a.dropSession(key)
		}
	}
	a.sessionMu.Unlock()
	// The caller stays signed in with no organisation, where undo is offered.
	return a.enter(w, r, "", "")
}

func (a *application) restoreOrganisation(w http.ResponseWriter, r *http.Request) (any, error) {
	p := identity(r.Context())
	tenant := r.PathValue("id")
	var role string
	var cancelled, suspended bool
	err := a.catalog.QueryRow(`SELECT m.role,c.was_cancelled,c.was_suspended FROM tenant_memberships m JOIN closures c ON c.tenant_id=m.tenant_id
 WHERE m.tenant_id=? AND m.subject=? AND c.purging_at=0`, tenant, p.ID).Scan(&role, &cancelled, &suspended)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (role != "owner" || localAccount(p)) {
		return nil, forbidden()
	}
	if err != nil {
		return nil, err
	}
	if err := a.limiters.check("switch:"+p.ID, 20); err != nil {
		return nil, err
	}
	// Undo only what closing did: a subscription the customer had cancelled
	// before must not start charging again.
	if !cancelled {
		if err := a.setSubscriptionCancel(tenant, false); err != nil {
			return nil, err
		}
	}
	err = inTx(a.catalog, func(tx *sql.Tx) error {
		res, err := tx.Exec("DELETE FROM closures WHERE tenant_id=? AND purging_at=0", tenant)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return forbidden()
		}
		// Closing and undoing it must not lift the operator's suspension.
		status := "active"
		if suspended {
			status = "suspended"
		}
		if _, err := tx.Exec("UPDATE tenants SET status=? WHERE id=?", status, tenant); err != nil {
			return err
		}
		actor := p
		actor.TenantID = tenant
		return logAction(tx, actor, "organisation_restore", tenant, "")
	})
	if err != nil {
		return nil, err
	}
	return a.enter(w, r, tenant, "owner")
}

// closureWorker does the periodic work on organisations: removing closed ones,
// matching payments to Stripe and mailing what owners must know.
func (a *application) closureWorker(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	var noticed time.Time
	for {
		if err := a.syncCollection(); err != nil {
			slog.Error("payment collection not yet changed in Stripe", "error", err)
		}
		if now := time.Now(); now.Sub(noticed) >= noticeInterval {
			noticed = now
			if err := a.mailNotices(ctx, now); err != nil && ctx.Err() == nil {
				slog.Error("notices not mailed", "error", err)
			}
		}
		if err := a.mailAnnouncements(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Error("announcements not mailed", "error", err)
		}
		if err := a.findSubscriptions(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Error("subscriptions bought after the backup not yet looked up", "error", err)
		}
		if err := a.checkSubscriptions(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Error("subscriptions not compared with Stripe", "error", err)
		}
		if err := a.mailClosures(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Error("owners not told of a closure", "error", err)
		}
		if err := a.purgeClosed(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Error("closed organisation not yet removed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// purgeClosed advances every closure past its grace period. It is safe to run
// again after any failure: a step that already happened does nothing.
func (a *application) purgeClosed(ctx context.Context, now time.Time) error {
	rows, err := a.catalog.Query("SELECT tenant_id FROM closures WHERE completed_at=0 AND purge_after<=?", now.UnixMilli())
	if err != nil {
		return err
	}
	var due []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		due = append(due, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var failed error
	for _, tenant := range due {
		if err := a.purgeTenant(ctx, tenant, now); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

func (a *application) purgeTenant(ctx context.Context, tenant string, now time.Time) error {
	// From here on there is no undo.
	if _, err := a.catalog.Exec("UPDATE closures SET purging_at=? WHERE tenant_id=? AND purging_at=0", now.UnixMilli(), tenant); err != nil {
		return err
	}
	if err := a.endSubscription(tenant); err != nil {
		return err
	}
	if !a.maintenanceMu.TryLock() {
		return nil // next tick
	}
	defer a.maintenanceMu.Unlock()
	if err := a.finishReplacement(ctx); err != nil {
		return err
	}
	a.writeMu.Lock()
	a.mu.RLock()
	var files []part
	var size int64
	for _, p := range a.files {
		if tenantOrDefault(p.Tenant) == tenant {
			files = append(files, p)
			size += p.totalBytes()
		}
	}
	a.mu.RUnlock()
	var err error
	if len(files) > 0 {
		err = a.install("", manifest{}, files, func(tx *sql.Tx) error {
			_, err := tx.Exec("UPDATE closures SET files=files+?, bytes=bytes+? WHERE tenant_id=?", len(files), size, tenant)
			return err
		})
	}
	a.writeMu.Unlock()
	if err != nil {
		return err
	}
	if err := a.collectRetired(ctx); err != nil {
		return err
	}
	// The record is only complete once every object is gone.
	var left int
	if err := a.catalog.QueryRow("SELECT count(*) FROM files WHERE tenant_id=?", tenant).Scan(&left); err != nil || left > 0 {
		return err
	}
	// Before the keys go: older lines are recognised by them.
	if err := a.removeAudit(ctx, tenant); err != nil {
		return err
	}
	a.writeMu.Lock()
	delete(a.recent.windows, tenant)
	a.writeMu.Unlock()
	return inTx(a.catalog, func(tx *sql.Tx) error {
		if _, err := tx.Exec("PRAGMA defer_foreign_keys=ON"); err != nil {
			return err
		}
		for _, table := range closedTables {
			if _, err := tx.Exec("DELETE FROM "+table+" WHERE tenant_id=?", tenant); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("DELETE FROM settings WHERE name=?", retentionSetting(tenant)); err != nil {
			return err
		}
		// Owners stay so that they can read the completion record.
		if _, err := tx.Exec("DELETE FROM tenant_memberships WHERE tenant_id=? AND role<>'owner'", tenant); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE tenants SET status='closed' WHERE id=?", tenant); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE closures SET completed_at=?,told='[]' WHERE tenant_id=?", now.UnixMilli(), tenant); err != nil {
			return err
		}
		return logAction(tx, principal{ID: "system", TenantID: "tenant_default"}, "organisation_purged", tenant, "Data removed")
	})
}

// exportData streams every visible record of the organisation as NDJSON. It
// works one service hour at a time through a private file, so that a slow
// download never holds back maintenance or other readers.
func (a *application) exportData(w http.ResponseWriter, r *http.Request) (any, error) {
	p := identity(r.Context())
	tenant := tenantOrDefault(p.TenantID)
	places := fewExports
	if disk := diskSpace(a.root); disk != nil && disk.Free > exportSpace {
		places = maxExports
	}
	control := http.NewResponseController(w)
	export, err := a.exports.begin(tenant, p.ID, places, control.SetWriteDeadline)
	if err != nil {
		return nil, err
	}
	defer export.finish()
	if r.URL.Query().Get("check") == "true" { // lets the console explain a refusal before the browser downloads
		return map[string]bool{"ready": true}, nil
	}
	if err := a.limiters.check("export:"+tenant, 2); err != nil {
		return nil, err
	}
	type slot struct {
		service string
		hour    int64
	}
	of := func(f part) slot { return slot{f.Service, f.Start.Truncate(time.Hour).Unix()} }
	a.mu.RLock()
	seen := map[slot]bool{}
	var slots []slot
	for _, f := range a.files {
		if tenantOrDefault(f.Tenant) == tenant && !seen[of(f)] {
			seen[of(f)] = true
			slots = append(slots, of(f))
		}
	}
	a.mu.RUnlock()
	slices.SortFunc(slots, func(x, y slot) int {
		if x.hour != y.hour {
			return int(x.hour - y.hour)
		}
		if x.service < y.service {
			return -1
		}
		return 1
	})
	if err := logAction(a.catalog, p, "organisation_export", tenant, ""); err != nil {
		return nil, err
	}
	buffer, err := os.CreateTemp(a.path("segments"), ".download-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(buffer.Name())
	defer buffer.Close()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", `attachment; filename="cairn-export.ndjson"`)
	write := func(want slot) error {
		// Reading is the heavy part. Exports take turns, one hour each; sending
		// is not part of a turn, so a slow download holds nobody up.
		select {
		case a.exports.reading <- struct{}{}:
			defer func() { <-a.exports.reading }()
		case <-r.Context().Done():
			return r.Context().Err()
		}
		a.pins.RLock()
		defer a.pins.RUnlock()
		// Files are chosen now, not at the start: a merge may have replaced them.
		a.mu.RLock()
		var files []part
		for _, f := range a.files {
			if tenantOrDefault(f.Tenant) == tenant && of(f) == want {
				files = append(files, f)
			}
		}
		a.mu.RUnlock()
		out := json.NewEncoder(buffer)
		for _, f := range files {
			if err := a.eachEvent(r.Context(), f, true, func(e event) error {
				return out.Encode(map[string]any{"log_id": e.ID, "timestamp": e.Timestamp.UTC().Format(time.RFC3339Nano),
					"service": e.Service, "level": e.Level, "trace_id": e.Trace, "message": e.Message, "attributes": json.RawMessage(e.Attributes)})
			}); err != nil {
				return err
			}
		}
		return nil
	}
	piece := make([]byte, exportChunk)
	for _, next := range slots {
		err := buffer.Truncate(0)
		if err == nil {
			_, err = buffer.Seek(0, io.SeekStart)
		}
		if err == nil {
			err = write(next)
		}
		if err == nil {
			_, err = buffer.Seek(0, io.SeekStart)
		}
		for err == nil {
			n, readErr := buffer.Read(piece)
			if readErr == io.EOF {
				break
			}
			if err = readErr; err == nil {
				err = export.send(w, piece[:n])
			}
		}
		if err != nil {
			slog.Warn("export interrupted", "tenant", tenant, "error", err)
			// The status is already sent: break the connection so that a
			// partial file cannot be mistaken for a complete one.
			panic(http.ErrAbortHandler)
		}
	}
	return nil, nil
}
