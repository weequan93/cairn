package main

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The operator's view across organisations: what each uses and pays for, and
// whether the instance is healthy. It reads accounts and counters only, never
// log content.

type platformOrganisation struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Status     string     `json:"status"`
	CreatedAt  time.Time  `json:"created_at"`
	PurgeAfter *time.Time `json:"purge_after,omitempty"`

	Owners  string `json:"owners"`
	Members int    `json:"members"`

	// Plan is empty for organisations the operator manages by hand.
	Plan         string `json:"plan"`
	Subscription string `json:"subscription_status"`
	PastDue      bool   `json:"past_due"`
	WritesPaused bool   `json:"writes_paused"`

	Quota       tenantQuota `json:"quota"`
	MonthBytes  int64       `json:"month_bytes"`
	MonthEvents int64       `json:"month_events"`
	MonthQuery  int64       `json:"month_queries"`
	LastIngest  *time.Time  `json:"last_ingest,omitempty"`
	Files       int         `json:"files"`
	StoredBytes int64       `json:"stored_bytes"`
}

// each runs a query and hands every row to scan.
func (a *application) each(scan func(*sql.Rows) error, query string, args ...any) error {
	rows, err := a.catalog.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// platformOrganisations lists the newest first, those already removed last. q
// finds a name, an ID or the address of an owner.
func (a *application) platformOrganisations(_ http.ResponseWriter, r *http.Request) (any, error) {
	limit, offset, err := pagination(r)
	if err != nil {
		return nil, err
	}
	items := []*platformOrganisation{}
	byID := map[string]*platformOrganisation{}
	err = a.each(func(rows *sql.Rows) error {
		var o platformOrganisation
		var created, purge, completed int64
		if err := rows.Scan(&o.ID, &o.Name, &o.Status, &created, &purge, &completed); err != nil {
			return err
		}
		o.CreatedAt = time.UnixMilli(created).UTC()
		if completed == 0 {
			o.PurgeAfter = timestamp(purge)
		}
		items = append(items, &o)
		return nil
	}, `SELECT t.id,t.name,t.status,t.created_at,COALESCE(c.purge_after,0),COALESCE(c.completed_at,0)
 FROM tenants t LEFT JOIN closures c ON c.tenant_id=t.id
 WHERE ?1='' OR instr(lower(t.name),lower(?1))>0 OR instr(t.id,?1)>0 OR EXISTS(SELECT 1 FROM tenant_memberships m JOIN users u ON u.subject=m.subject
  WHERE m.tenant_id=t.id AND m.role='owner' AND instr(lower(u.email),lower(?1))>0)
 ORDER BY t.status='closed',t.created_at DESC,t.id LIMIT ?2 OFFSET ?3`, strings.TrimSpace(r.URL.Query().Get("q")), limit+1, offset)
	if err != nil {
		return nil, err
	}
	out := page(items, limit, offset)
	items = out["items"].([]*platformOrganisation)
	ids := []string{}
	for _, o := range items {
		byID[o.ID] = o
		ids = append(ids, o.ID)
	}
	shown := asText(ids)
	err = a.each(func(rows *sql.Rows) error {
		var id, owners string
		var members int
		if err := rows.Scan(&id, &members, &owners); err != nil {
			return err
		}
		if o := byID[id]; o != nil {
			o.Members, o.Owners = members, owners
		}
		return nil
	}, `SELECT m.tenant_id,count(*),COALESCE(group_concat(CASE WHEN m.role='owner' THEN COALESCE(NULLIF(u.email,''),m.subject) END,', '),'')
 FROM tenant_memberships m LEFT JOIN users u ON u.subject=m.subject
 WHERE m.tenant_id IN (SELECT value FROM json_each(?)) GROUP BY m.tenant_id`, shown)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	err = a.each(func(rows *sql.Rows) error {
		var id string
		var bytes, events, queries, last int64
		if err := rows.Scan(&id, &bytes, &events, &queries, &last); err != nil {
			return err
		}
		if o := byID[id]; o != nil {
			o.MonthBytes, o.MonthEvents, o.MonthQuery, o.LastIngest = bytes, events, queries, timestamp(last)
		}
		return nil
	}, `SELECT tenant_id,
 COALESCE(SUM(CASE WHEN metric='ingest_bytes' AND month=?1 THEN quantity END),0),
 COALESCE(SUM(CASE WHEN metric='ingest_events' AND month=?1 THEN quantity END),0),
 COALESCE(SUM(CASE WHEN metric='query_calls' AND month=?1 THEN quantity END),0),
 COALESCE(MAX(CASE WHEN metric='ingest_events' THEN last_at END),0)
 FROM usage_months WHERE tenant_id IN (SELECT value FROM json_each(?2)) GROUP BY tenant_id`, usageMonth(now), shown)
	if err != nil {
		return nil, err
	}
	for _, o := range items {
		if o.Quota, err = a.quotaFor(o.ID); errors.Is(err, sql.ErrNoRows) {
			o.Quota = tenantQuota{TenantID: o.ID}
		} else if err != nil {
			return nil, err
		}
		s, planned, err := loadSubscription(a.catalog, o.ID)
		if err != nil {
			return nil, err
		}
		if planned {
			o.Plan, o.Subscription = s.effective(now).Name, s.Status
			o.PastDue, o.WritesPaused = s.overdue(now) > 0, s.writesPaused(now)
		}
	}
	a.mu.RLock()
	for _, p := range a.files {
		if o := byID[tenantOrDefault(p.Tenant)]; o != nil {
			o.Files++
			o.StoredBytes += p.Bytes
			for _, b := range p.Blobs {
				o.StoredBytes += b.Bytes
			}
		}
	}
	a.mu.RUnlock()
	return out, nil
}

// troubledFile is a data file that maintenance cannot process. The path names a
// service of the customer, so the operator gets the segment instead.
type troubledFile struct {
	Tenant  string    `json:"tenant_id"`
	Segment string    `json:"segment"`
	Since   time.Time `json:"since"`
	Retry   time.Time `json:"retry_at"`
	Lost    bool      `json:"lost"` // never archived and no longer readable
}

type platformStatus struct {
	Disk        *volumeUsage `json:"disk"`
	WALBytes    int64        `json:"wal_bytes"`
	WALCount    int          `json:"wal_segments"`
	Archive     bool         `json:"archive"`
	ArchiveOK   bool         `json:"archive_ok"`
	Pending     int          `json:"pending_uploads"`
	UploadFails uint64       `json:"upload_failures"`
	LastUpload  *time.Time   `json:"last_upload,omitempty"`
	Mirrored    bool         `json:"mirrored"`
	MirrorOK    bool         `json:"mirror_ok"`
	LeaseOK     bool         `json:"writer_lease_ok"`
	// Storage maintenance: when it last began to fail, and files set aside.
	FailingSince *time.Time     `json:"maintenance_failing_since,omitempty"`
	FailingError string         `json:"maintenance_error,omitempty"`
	TroubleCount int            `json:"files_set_aside"`
	Troubles     []troubledFile `json:"troubled_files,omitempty"`
	// Counted since the process started.
	Accepted  uint64 `json:"accepted"`
	Rejected  uint64 `json:"rejected"`
	ParseFail uint64 `json:"parse_errors"`
	// Alert webhooks that gave up in the last day, and closures past due.
	FailedAlerts int `json:"failed_alert_deliveries"`
	StuckPurges  int `json:"overdue_purges"`
	// Paid plans whose subscription Stripe does not know.
	LostPlans int `json:"missing_subscriptions"`
	// Prices of running subscriptions that the configuration does not list.
	UnknownPrices []string `json:"unknown_prices,omitempty"`
	// A proxy that trusted_proxies does not list.
	UnknownProxy *string `json:"unknown_proxy,omitempty"`
}

func (a *application) platformHealth(_ http.ResponseWriter, _ *http.Request) (any, error) {
	out := platformStatus{
		Disk: diskSpace(a.root), Archive: a.disk.remote != nil, ArchiveOK: a.disk.remoteOK.Load(),
		UploadFails: a.disk.failures.Load(), LastUpload: timestamp(a.disk.uploaded.Load()),
		Mirrored: a.mirror != nil, LeaseOK: a.assertWriterLease() == nil,
		Accepted: a.stats.accepted.Load(), Rejected: a.stats.rejected.Load(), ParseFail: a.stats.parsedBad.Load(),
	}
	out.UnknownProxy = a.unknownProxy.Load()
	out.MirrorOK = out.Mirrored && a.mirror.available() == nil
	if since, err := a.failingSince(); err != nil {
		out.FailingSince, out.FailingError = &since, err.Error()
	}
	troubles := a.currentTroubles()
	out.TroubleCount = len(troubles)
	for _, t := range troubles[:min(len(troubles), 20)] {
		out.Troubles = append(out.Troubles, troubledFile{tenantOrDefault(t.file.Tenant), t.file.segmentID(), t.since.UTC(), t.next.UTC(), t.lost})
	}
	var err error
	if out.WALBytes, out.WALCount, err = a.backlog(); err != nil {
		return nil, err
	}
	if out.Archive {
		a.mu.RLock()
		for _, p := range a.files {
			if p.UploadedAt == 0 {
				out.Pending++
			}
		}
		a.mu.RUnlock()
	}
	// The worker runs every minute, so an hour late means it keeps failing.
	now := time.Now()
	err = a.catalog.QueryRow(`SELECT (SELECT count(*) FROM alert_deliveries d JOIN alert_events e ON e.id=d.event_id JOIN alert_rules r ON r.id=e.rule_id
 WHERE d.status='failed' AND d.updated_at>?3 AND NOT `+alertRetried+`),
 (SELECT count(*) FROM closures WHERE completed_at=0 AND purge_after<?4),
 (SELECT count(*) FROM subscriptions WHERE missing_since>0)`, now.Add(-alertRetryAge).UnixMilli(), alertAttempts, now.Add(-day).UnixMilli(), now.Add(-time.Hour).UnixMilli()).Scan(&out.FailedAlerts, &out.StuckPurges, &out.LostPlans)
	if err != nil {
		return nil, err
	}
	err = a.each(func(rows *sql.Rows) error {
		var price string
		err := rows.Scan(&price)
		// Just configured, and not read back from Stripe yet.
		if a.options.Stripe.planFor(price) == "" {
			out.UnknownPrices = append(out.UnknownPrices, price)
		}
		return err
	}, "SELECT DISTINCT unknown_price FROM subscriptions WHERE unknown_price<>'' ORDER BY 1 LIMIT 20")
	return out, err
}

type platformRecord struct {
	ID           int64     `json:"id"`
	Time         time.Time `json:"timestamp"`
	Organisation string    `json:"organisation"`
	Actor        string    `json:"actor"`
	ObjectName   string    `json:"object_name,omitempty"`
	Action       string    `json:"action"`
	Object       string    `json:"object"`
	Detail       string    `json:"detail"`
	IP           string    `json:"source_ip"`
}

// platformAudit lists what the operator account did, in any organisation, and
// what the system did on its behalf. Customers' own actions are not included, nor
// are the operator's log searches, which would bury the rest: the audit log of the
// operator's own organisation has those.
func (a *application) platformAudit(_ http.ResponseWriter, r *http.Request) (any, error) {
	before := int64(1<<63 - 1)
	if cursor := r.URL.Query().Get("cursor"); cursor != "" {
		var err error
		if before, err = strconv.ParseInt(cursor, 10, 64); err != nil || before <= 0 {
			return nil, invalid("Invalid audit cursor")
		}
	}
	const size = 50
	items := []platformRecord{}
	err := a.each(func(rows *sql.Rows) error {
		var e platformRecord
		var ms int64
		if err := rows.Scan(&e.ID, &ms, &e.Organisation, &e.Actor, &e.Action, &e.Object, &e.Detail, &e.IP, &e.ObjectName); err != nil {
			return err
		}
		e.Time = time.UnixMilli(ms).UTC()
		items = append(items, e)
		return nil
	}, `SELECT l.id,l.ts,COALESCE(t.name,l.tenant_id),l.actor,l.action,l.object,l.detail,l.source_ip,COALESCE((SELECT name FROM tenants o WHERE o.id=l.object),(SELECT email FROM users u WHERE u.subject=l.object),'')
 FROM audit_log l LEFT JOIN tenants t ON t.id=l.tenant_id WHERE (l.actor='admin' AND l.action NOT IN ('console_query','ai_query','human_query') OR l.action IN ('organisation_purged','account_deleted')) AND l.id<? ORDER BY l.id DESC LIMIT ?`, before, size+1)
	if err != nil {
		return nil, err
	}
	next := ""
	if len(items) > size {
		items = items[:size]
		next = strconv.FormatInt(items[size-1].ID, 10)
	}
	return map[string]any{"items": items, "next_cursor": next}, nil
}
