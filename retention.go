package main

import (
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"time"
)

type retention struct {
	Default   int            `json:"default_days"`
	Overrides map[string]int `json:"overrides"`
}

type expiration struct {
	Partitions int    `json:"partitions"`
	Files      int    `json:"files"`
	Bytes      int64  `json:"bytes"`
	Token      string `json:"estimate_token"`
}

// The platform policy is stored as "retention". A tenant that saves its own
// policy gets "retention:<tenant>"; until then it follows the platform one.
func retentionSetting(tenant string) string {
	if tenantOrDefault(tenant) == "tenant_default" {
		return "retention"
	}
	return "retention:" + tenant
}

// retentionFor returns the policy in force for a tenant and the setting it came from.
func (s *store) retentionFor(tenant string) (retention, string, error) {
	var own *retention
	name := retentionSetting(tenant)
	if err := s.setting(name, &own); err != nil {
		return retention{}, "", err
	}
	if own == nil && name != "retention" {
		name = "retention"
		if err := s.setting(name, &own); err != nil {
			return retention{}, "", err
		}
	}
	if own == nil {
		own = &retention{}
	}
	if own.Overrides == nil {
		own.Overrides = map[string]int{}
	}
	return *own, name, nil
}

func (cfg retention) days(service string) int {
	if override, ok := cfg.Overrides[service]; ok {
		return override
	}
	return cfg.Default
}

// policy returns false for files that are outside the plan.
func (s *store) expirationPlan(policy func(tenant string) (retention, bool), now time.Time) (expiration, []part) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var totals expiration
	files := []part{}
	groups := map[string]bool{}
	for _, f := range s.files {
		cfg, included := policy(tenantOrDefault(f.Tenant))
		if !included {
			continue
		}
		days := cfg.days(f.Service)
		// Wait until the entire UTC hour is beyond retention.
		if days == 0 || f.End.Truncate(time.Hour).Add(time.Hour).After(now.UTC().AddDate(0, 0, -days)) {
			continue
		}
		files = append(files, f)
		groups[tenantOrDefault(f.Tenant)+"\x00"+f.Service+"\x00"+f.Start.UTC().Format("2006010215")] = true
		totals.Bytes += f.totalBytes()
	}
	totals.Files = len(files)
	totals.Partitions = len(groups)
	return totals, files
}

// storedPolicies loads the policy of every tenant that currently has files.
func (s *store) storedPolicies() (map[string]retention, map[string]string, error) {
	s.mu.RLock()
	tenants := map[string]bool{}
	for _, f := range s.files {
		tenants[tenantOrDefault(f.Tenant)] = true
	}
	s.mu.RUnlock()
	policies, names := map[string]retention{}, map[string]string{}
	for tenant := range tenants {
		cfg, name, err := s.retentionFor(tenant)
		if err != nil {
			return nil, nil, err
		}
		policies[tenant], names[tenant] = cfg, name
	}
	return policies, names, nil
}

func (s *store) expire(now time.Time) error {
	policies, _, err := s.storedPolicies()
	if err != nil {
		return err
	}
	_, files := s.expirationPlan(func(tenant string) (retention, bool) {
		cfg, ok := policies[tenant]
		return cfg, ok
	}, now)
	if len(files) == 0 {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.install("", manifest{}, files, func(tx *sql.Tx) error {
		// Each tenant's audit log records only its own expired data.
		totals := map[string]*expiration{}
		for _, f := range files {
			tenant := tenantOrDefault(f.Tenant)
			if totals[tenant] == nil {
				totals[tenant] = &expiration{}
			}
			totals[tenant].Files++
			totals[tenant].Bytes += f.totalBytes()
		}
		for tenant, impact := range totals {
			raw, _ := json.Marshal(impact)
			if err := logAction(tx, principal{TenantID: tenant}, "retention_expire", "files", string(raw)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (a *application) getRetention(_ http.ResponseWriter, r *http.Request) (any, error) {
	cfg, _, err := a.retentionFor(identity(r.Context()).TenantID)
	return cfg, err
}

func (a *application) putRetention(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Default   *int           `json:"default_days"`
		Overrides map[string]int `json:"overrides"`
		Dry       bool           `json:"dry_run"`
		Confirm   bool           `json:"confirm"`
		Token     string         `json:"estimate_token"`
	}
	if err := bodyJSON(r, &in); err != nil {
		return nil, err
	}
	if in.Default == nil || *in.Default < 0 || *in.Default > 36500 || len(in.Overrides) > 1000 {
		return nil, invalid("Use 0 (unlimited) to 36500 days")
	}
	if in.Overrides == nil {
		in.Overrides = map[string]int{}
	}
	for service, days := range in.Overrides {
		if !validName(service, 128) || days < 0 || days > 36500 {
			return nil, invalid("Invalid retention override")
		}
	}
	cfg := retention{Default: *in.Default, Overrides: in.Overrides}
	if !a.maintenanceMu.TryLock() {
		return nil, busyMaintenance()
	}
	defer a.maintenanceMu.Unlock()
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	actor := identity(r.Context())
	current, _, err := a.retentionFor(actor.TenantID)
	if err != nil {
		return nil, err
	}
	// The change reaches the files of every tenant that follows this setting.
	setting := retentionSetting(actor.TenantID)
	_, names, err := a.storedPolicies()
	if err != nil {
		return nil, err
	}
	own := tenantOrDefault(actor.TenantID)
	impact, files := a.expirationPlan(func(tenant string) (retention, bool) {
		return cfg, tenant == own || setting == "retention" && names[tenant] == "retention"
	}, time.Now())
	paths := make([]string, len(files))
	for i, p := range files {
		paths[i] = p.Path
	}
	slices.Sort(paths)
	impact.Token = a.consent(actor, "retention", setting, current, cfg, paths)
	if in.Dry || r.URL.Query().Get("dry_run") == "true" {
		return impact, nil
	}
	if !in.Confirm || !hmac.Equal([]byte(in.Token), []byte(impact.Token)) {
		return nil, needPreview()
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	err = a.install("", manifest{}, files, func(tx *sql.Tx) error {
		if err := setSetting(tx, setting, cfg); err != nil {
			return err
		}
		return logAction(tx, actor, "retention_update", "retention", string(raw))
	})
	return cfg, err
}
