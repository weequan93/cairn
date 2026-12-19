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

func (s *store) retentionPolicy() (retention, error) {
	cfg := retention{Overrides: map[string]int{}}
	err := s.setting("retention", &cfg)
	return cfg, err
}

func (cfg retention) days(service string) int {
	if override, ok := cfg.Overrides[service]; ok {
		return override
	}
	return cfg.Default
}

func (s *store) expirationPlan(cfg retention, now time.Time) (expiration, []part) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var totals expiration
	files := []part{}
	groups := map[string]bool{}
	for _, f := range s.files {
		days := cfg.days(f.Service)
		// Wait until the entire UTC hour is beyond retention.
		if days == 0 || f.End.Truncate(time.Hour).Add(time.Hour).After(now.UTC().AddDate(0, 0, -days)) {
			continue
		}
		files = append(files, f)
		groups[f.Service+"\x00"+f.Start.UTC().Format("2006010215")] = true
		totals.Bytes += f.totalBytes()
	}
	totals.Files = len(files)
	totals.Partitions = len(groups)
	return totals, files
}

func (s *store) expire(now time.Time) error {
	cfg, err := s.retentionPolicy()
	if err != nil {
		return err
	}
	impact, files := s.expirationPlan(cfg, now)
	if len(files) == 0 {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.install("", manifest{}, files, func(tx *sql.Tx) error {
		raw, _ := json.Marshal(impact)
		return logAction(tx, principal{}, "retention_expire", "files", string(raw))
	})
}

func (a *application) getRetention(_ http.ResponseWriter, _ *http.Request) (any, error) {
	return a.retentionPolicy()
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
	current, err := a.retentionPolicy()
	if err != nil {
		return nil, err
	}
	actor := identity(r.Context())
	impact, files := a.expirationPlan(cfg, time.Now())
	paths := make([]string, len(files))
	for i, p := range files {
		paths[i] = p.Path
	}
	slices.Sort(paths)
	impact.Token = a.consent(actor, "retention", current, cfg, paths)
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
		if err := setSetting(tx, "retention", cfg); err != nil {
			return err
		}
		return logAction(tx, actor, "retention_update", "retention", string(raw))
	})
	return cfg, err
}
