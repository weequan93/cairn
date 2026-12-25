package main

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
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
	sub, planned, err := loadSubscription(s.catalog, tenantOrDefault(tenant))
	if err != nil {
		return retention{}, "", err
	}
	if planned {
		return s.plannedRetention(tenant, sub.retentionDays(time.Now()))
	}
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

// plannedRetention is the organisation's own policy held within its plan. It
// does not follow the operator's policy.
func (s *store) plannedRetention(tenant string, limit int) (retention, string, error) {
	name := retentionSetting(tenant)
	cfg := retention{}
	if err := s.setting(name, &cfg); err != nil {
		return cfg, "", err
	}
	return cfg.within(limit), name, nil
}

// within holds the policy to what a plan allows. 0 means as long as that.
func (cfg retention) within(limit int) retention {
	return cfg.each(func(days int) int {
		if days == 0 || days > limit {
			return limit
		}
		return days
	})
}

func (cfg retention) each(change func(int) int) retention {
	out := retention{Default: change(cfg.Default), Overrides: map[string]int{}}
	for service, days := range cfg.Overrides {
		out.Overrides[service] = change(days)
	}
	return out
}

func (cfg retention) days(service string) int {
	if override, ok := cfg.Overrides[service]; ok {
		return override
	}
	return cfg.Default
}

// expired reports whether logs up to end are past a retention of days. It waits
// until the entire UTC hour is beyond retention.
func expired(end time.Time, days int, now time.Time) bool {
	return days > 0 && !end.Truncate(time.Hour).Add(time.Hour).After(now.UTC().AddDate(0, 0, -days))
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
		if !expired(f.End, cfg.days(f.Service), now) {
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
	tenant := identity(r.Context()).TenantID
	cfg, _, err := a.retentionFor(tenant)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"default_days": cfg.Default, "overrides": cfg.Overrides}
	sub, planned, err := loadSubscription(a.catalog, tenantOrDefault(tenant))
	if planned {
		out["max_days"] = sub.effective(time.Now()).RetentionDays
	}
	return out, err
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
	wait, stop := context.WithTimeout(r.Context(), 10*time.Second)
	defer stop()
	if !a.lockMaintenance(wait) {
		return nil, busyMaintenance()
	}
	defer a.maintenanceMu.Unlock()
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	actor := identity(r.Context())
	paid, planned, err := loadSubscription(a.catalog, tenantOrDefault(actor.TenantID))
	if err != nil {
		return nil, err
	}
	applied := cfg
	if planned {
		now := time.Now()
		limit := paid.effective(now).RetentionDays
		for _, days := range append(slices.Collect(maps.Values(cfg.Overrides)), cfg.Default) {
			if days < 1 || days > limit {
				return nil, planRequired(fmt.Sprintf("The plan keeps logs for 1 to %d days", limit))
			}
		}
		// Whoever takes all that the plan allows gets more when the plan grows,
		// so that is stored as such and not as today's number of days.
		cfg = cfg.each(func(days int) int {
			if days == limit {
				return 0
			}
			return days
		})
		applied = cfg.within(paid.retentionDays(now))
	}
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
		return applied, tenant == own || setting == "retention" && names[tenant] == "retention"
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
	return applied, err
}
