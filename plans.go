package main

import (
	"database/sql"
	"errors"
	"maps"
	"net/http"
	"slices"
	"time"
)

// Plans apply to organisations that have a subscription row: those created by
// sign-up. Organisations the operator manages by hand have none and keep their
// stored quotas and retention.

type pricePlan struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	PriceUSD       int    `json:"price_usd"` // per month; a year costs ten
	BytesMonthly   int64  `json:"bytes_monthly"`
	QueriesMonthly int64  `json:"queries_monthly"`
	RetentionDays  int    `json:"retention_days"`
	Members        int    `json:"members"`
	Alerts         bool   `json:"alerts"`
}

var plans = []pricePlan{
	{ID: "free", Name: "Free", BytesMonthly: 1_000_000_000, QueriesMonthly: 1_000, RetentionDays: 3, Members: 2},
	{ID: "team", Name: "Team", PriceUSD: 29, BytesMonthly: 30_000_000_000, QueriesMonthly: 20_000, RetentionDays: 14, Members: 10, Alerts: true},
	{ID: "business", Name: "Business", PriceUSD: 99, BytesMonthly: 150_000_000_000, QueriesMonthly: 100_000, RetentionDays: 30, Members: 50, Alerts: true},
}

func planByID(id string) pricePlan {
	for _, p := range plans {
		if p.ID == id {
			return p
		}
	}
	return plans[0]
}

const (
	day            = 24 * time.Hour
	pastDuePause   = 7 * day  // unpaid this long, writes stop
	pastDueExpire  = 30 * day // unpaid this long, the free limits apply
	retentionGrace = 7 * day  // a shorter retention waits this long before deleting
)

type subscription struct {
	Plan, Status, Customer, ID string
	PeriodEnd, PastDueSince    int64 // Unix milliseconds
	Cancelling                 bool
	KeepDays                   int // the longer retention still honoured
	KeepUntil                  int64
}

type rowQuerier interface {
	QueryRow(string, ...any) *sql.Row
}

func loadSubscription(q rowQuerier, tenant string) (subscription, bool, error) {
	var s subscription
	err := q.QueryRow(`SELECT plan,status,stripe_customer_id,stripe_subscription_id,period_end,past_due_since,cancelling,keep_days,keep_until FROM subscriptions WHERE tenant_id=?`, tenant).
		Scan(&s.Plan, &s.Status, &s.Customer, &s.ID, &s.PeriodEnd, &s.PastDueSince, &s.Cancelling, &s.KeepDays, &s.KeepUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return s, false, nil
	}
	return s, err == nil, err
}

func (s subscription) overdue(now time.Time) time.Duration {
	if s.Status != "past_due" && s.Status != "unpaid" || s.PastDueSince == 0 {
		return 0
	}
	return now.Sub(time.UnixMilli(s.PastDueSince))
}

// effective is the plan whose limits apply now.
func (s subscription) effective(now time.Time) pricePlan {
	switch s.Status {
	case "active", "trialing":
		return planByID(s.Plan)
	case "past_due", "unpaid":
		if s.overdue(now) < pastDueExpire {
			return planByID(s.Plan)
		}
	}
	return plans[0]
}

func (s subscription) writesPaused(now time.Time) bool {
	overdue := s.overdue(now)
	return overdue >= pastDuePause && overdue < pastDueExpire
}

// retentionDays is the longest retention the organisation may use now. Data is
// never deleted the moment a payment lapses or a plan shrinks.
func (s subscription) retentionDays(now time.Time) int {
	days := s.effective(now).RetentionDays
	if s.KeepUntil > now.UnixMilli() {
		days = max(days, s.KeepDays)
	}
	if overdue := s.overdue(now); overdue >= pastDueExpire && overdue < pastDueExpire+retentionGrace {
		days = max(days, planByID(s.Plan).RetentionDays)
	}
	return days
}

// memberLimit is how many members a tenant may have, or 0 for no limit.
func memberLimit(q rowQuerier, tenant string) (int, error) {
	s, planned, err := loadSubscription(q, tenant)
	if err != nil || !planned {
		return 0, err
	}
	return s.effective(time.Now()).Members, nil
}

func planRequired(message string) error {
	return failure(402, "PLAN_REQUIRED", message, "Change the plan on the plan page.")
}

// checkSeats refuses when holding one more member would pass the plan's limit.
// pending counts invitations that would also become members.
func checkSeats(tx *sql.Tx, tenant string, limit int, pending bool) error {
	if limit == 0 {
		return nil
	}
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM tenant_memberships WHERE tenant_id=?", tenant).Scan(&n); err != nil {
		return err
	}
	if pending {
		var invited int
		if err := tx.QueryRow("SELECT count(*) FROM invitations WHERE tenant_id=? AND accepted_at=0 AND revoked_at=0 AND expires_at>?", tenant, time.Now().UnixMilli()).Scan(&invited); err != nil {
			return err
		}
		n += invited
	}
	if n >= limit {
		return planRequired("The plan has no free member seats")
	}
	return nil
}

func (a *application) planInfo(_ http.ResponseWriter, r *http.Request) (any, error) {
	tenant := tenantOrDefault(identity(r.Context()).TenantID)
	s, planned, err := loadSubscription(a.catalog, tenant)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"managed": planned, "plans": plans, "payments": a.options.Stripe.enabled()}
	if a.options.Stripe.enabled() {
		out["offers"] = slices.Sorted(maps.Keys(a.options.Stripe.Prices))
	}
	if !planned {
		return out, nil
	}
	now := time.Now()
	month := now.UTC().Format("2006-01")
	var bytes, queries, members int64
	if err := a.catalog.QueryRow(`SELECT COALESCE(SUM(CASE WHEN metric='ingest_bytes' THEN quantity ELSE 0 END),0), COALESCE(SUM(CASE WHEN metric='query_calls' THEN quantity ELSE 0 END),0)
 FROM usage_events WHERE tenant_id=? AND strftime('%Y-%m',occurred_at/1000,'unixepoch')=?`, tenant, month).Scan(&bytes, &queries); err != nil {
		return nil, err
	}
	if err := a.catalog.QueryRow("SELECT count(*) FROM tenant_memberships WHERE tenant_id=?", tenant).Scan(&members); err != nil {
		return nil, err
	}
	out["plan"] = s.effective(now)
	out["subscribed"] = s.Plan
	out["status"] = s.Status
	out["billed"] = s.Customer != ""
	out["cancelling"] = s.Cancelling
	out["period_end"] = timestamp(s.PeriodEnd)
	out["past_due_since"] = timestamp(s.PastDueSince)
	out["writes_paused"] = s.writesPaused(now)
	out["retention_days"] = s.retentionDays(now)
	out["used"] = map[string]int64{"bytes": bytes, "queries": queries, "members": members}
	return out, nil
}
