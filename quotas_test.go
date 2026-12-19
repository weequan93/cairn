package main

import (
	"testing"
	"time"
)

func TestTenantQuotaBlocksIngest(t *testing.T) {
	s := testStore(t, t.TempDir())
	if _, err := s.catalog.Exec("UPDATE tenant_quotas SET events_monthly=1,bytes_monthly=0 WHERE tenant_id='tenant_default'"); err != nil {
		t.Fatal(err)
	}
	a := newApplication(s, appOptions{WriteToken: "write", ReadToken: "read"})
	p, err := a.verify("write", "write", "test")
	if err != nil {
		t.Fatal(err)
	}
	b := batch{events: []event{{ID: "quota-1", Service: "api", Message: "one", Attributes: `{}`, Timestamp: time.Now().UTC()}}}
	if _, err = s.accept(b, p, "quota-1"); err != nil {
		t.Fatal(err)
	}
	b.events[0].ID = "quota-2"
	if _, err = s.accept(b, p, "quota-2"); err == nil || !isQuotaCode(err, "QUOTA_EVENTS") {
		t.Fatalf("expected quota error, got %v", err)
	}
}

func isQuotaCode(err error, code string) bool {
	e, ok := err.(*apiError)
	return ok && e.body.Code == code
}
