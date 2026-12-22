package main

import (
	"net/http"
	"strings"
	"time"
)

func (a *application) controls(mux *http.ServeMux) {
	a.api(mux, "POST /api/v1/login", false, a.login)
	a.api(mux, "GET /api/v1/login/oidc", false, a.oidcStart)
	a.api(mux, "GET /api/v1/login/oidc/callback", false, a.oidcReturn)
	a.api(mux, "GET /api/v1/login/options", false, func(http.ResponseWriter, *http.Request) (any, error) {
		return map[string]bool{"sso": a.options.OIDC.Issuer != ""}, nil
	})
	a.api(mux, "POST /api/v1/logout", false, a.logout)
	a.api(mux, "GET /api/v1/session", false, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return a.sessionInfo(identity(r.Context())), nil
	})
	a.api(mux, "GET /api/v1/overview", false, a.overview)
	a.api(mux, "GET /api/v1/services", false, a.services)
	a.api(mux, "POST /api/v1/assist/filters", false, a.suggestFilters)
	a.api(mux, "POST /api/v1/assist/parser", true, a.suggestParser)
	a.api(mux, "POST /api/v1/logs/search", false, a.searchLogs)
	a.api(mux, "GET /api/v1/logs/{id}", false, a.logDetail)
	a.api(mux, "GET /api/v1/logs/{id}/payload", false, a.logPayload)
	a.api(mux, "GET /api/v1/traces/{id}", false, a.traceDetail)
	a.api(mux, "GET /api/v1/audit", true, a.auditRecords)
	a.api(mux, "POST /api/v1/deletions/estimate", true, a.estimateDeletion)
	a.api(mux, "POST /api/v1/deletions", true, a.createDeletion)
	a.api(mux, "GET /api/v1/deletions", true, a.deletions)
	a.api(mux, "GET /api/v1/deletions/{id}", true, a.deletions)
	a.api(mux, "GET /api/v1/usage", true, a.usageInfo)
	a.api(mux, "GET /api/v1/quota", true, a.tenantQuota)
	a.api(mux, "PUT /api/v1/quota", true, platformOnly(a.updateTenantQuota))
	a.api(mux, "GET /api/v1/billing", true, a.billing)
	a.api(mux, "GET /api/v1/billing/export", true, a.billingCSV)
	a.api(mux, "PUT /api/v1/billing/prices", true, platformOnly(a.updateBillingPrice))
	a.api(mux, "GET /api/v1/members", true, a.members)
	a.api(mux, "PUT /api/v1/members/{subject}", true, a.addMember)
	a.api(mux, "DELETE /api/v1/members/{subject}", true, a.removeMember)
	a.api(mux, "GET /api/v1/tenants", true, a.tenants)
	a.api(mux, "POST /api/v1/tenants", true, a.createTenant)
	a.api(mux, "PUT /api/v1/tenants/{id}", true, a.updateTenant)
	a.api(mux, "GET /api/v1/alerts", true, a.alertRules)
	a.api(mux, "POST /api/v1/alerts", true, a.createAlertRule)
	a.api(mux, "PUT /api/v1/alerts/{id}", true, a.updateAlertRule)
	a.api(mux, "DELETE /api/v1/alerts/{id}", true, a.deleteAlertRule)
	a.api(mux, "GET /api/v1/alerts/events", true, a.alertEvents)
	a.api(mux, "POST /api/v1/alerts/{id}/evaluate", true, a.evaluateAlertHTTP)
	a.api(mux, "GET /api/v1/storage", true, platformOnly(a.storageInfo))
	a.api(mux, "POST /api/v1/parsers/detect", true, a.parserDetect)
	a.api(mux, "POST /api/v1/parsers/preview", true, a.parserPreview)
	a.api(mux, "GET /api/v1/parsers", true, a.parsers)
	a.api(mux, "GET /api/v1/parsers/{id}", true, a.parsers)
	a.api(mux, "GET /api/v1/parsers/{id}/failures", true, a.parserFailures)
	a.api(mux, "POST /api/v1/parsers", true, a.saveParser)
	a.api(mux, "PUT /api/v1/parsers/{id}", true, a.saveParser)
	a.api(mux, "DELETE /api/v1/parsers/{id}", true, a.removeParser)
	a.api(mux, "POST /api/v1/parsers/{id}/backtest", true, a.backtest)
	a.api(mux, "POST /api/v1/parsers/{id}/reparse", true, a.reparse)
	a.api(mux, "POST /api/v1/parsers/{id}/{action}", true, a.changeParser)
	a.api(mux, "POST /api/v1/storage/test", true, platformOnly(a.testStorage))
	a.api(mux, "PUT /api/v1/storage/price", true, platformOnly(a.updatePrice))
	a.api(mux, "GET /api/v1/retention", true, a.getRetention)
	a.api(mux, "PUT /api/v1/retention", true, a.putRetention)
	a.api(mux, "GET /api/v1/sources", true, a.sources)
	a.api(mux, "POST /api/v1/sources", true, a.createSource)
	a.api(mux, "PUT /api/v1/sources/{id}/timezone", true, a.sourceZone)
	a.api(mux, "POST /api/v1/sources/{id}/reissue", true, a.reissueSource)
	a.api(mux, "DELETE /api/v1/sources/{id}", true, a.deleteSource)
	a.api(mux, "GET /api/v1/sources/{id}/first-log", true, a.firstLog)
	a.api(mux, "GET /api/v1/sources/{id}/failures", true, a.sourceFailures)
	a.api(mux, "GET /api/v1/keys", true, a.keys)
	a.api(mux, "POST /api/v1/keys", true, a.createKey)
	a.api(mux, "POST /api/v1/keys/{id}/rotate", true, a.rotateKey)
	a.api(mux, "POST /api/v1/keys/{id}/revoke", true, a.revokeKey)
	a.api(mux, "PUT /api/v1/keys/{id}/limit", true, a.keyLimit)
	a.api(mux, "GET /api/v1/keys/{id}/usage", true, a.keyUsage)
}

func scopedKey(p principal, key string) string {
	if key == "" {
		return ""
	}
	if p.SourceID != "" {
		return p.SourceID + ":" + key
	}
	return p.ID + ":" + key
}

// Set server-owned source metadata after removing arbitrary client tags.
// A service mismatch rejects the entire request before writing the WAL.
func (s *store) bindBatch(b *batch, p principal) error {
	if p.Type != "write" {
		return forbidden()
	}
	b.sourceID = p.SourceID
	b.tenantID = p.TenantID
	rules, err := s.activeRules(p.SourceID, p.TenantID)
	if err != nil {
		return err
	}
	policy, _, err := s.retentionFor(p.TenantID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	size := 0
	for i := range b.events {
		e := &b.events[i]
		if p.Browser && e.ID != "" {
			e.ID = "browser-" + digest(p.ID+"\x00"+e.ID)
		}
		if len(p.Services) == 1 && e.Service == "unknown" {
			e.Service = p.Services[0]
		}
		if !p.allows(e.Service) {
			return forbidden()
		}
		attrs := decodeObject(e.Attributes)
		if attrs == nil {
			return invalid("Invalid attributes")
		}
		for k, v := range attrs {
			if strings.HasPrefix(k, "cairn.") || k == "parse_error" && !e.ParseError {
				put(attrs, "original."+k, v)
				delete(attrs, k)
			}
		}
		if p.SourceID != "" {
			attrs["cairn.source_id"] = p.SourceID
			if _, ok := attrs["env"]; !ok && p.Env != "" {
				attrs["env"] = p.Env
			}
		}
		rule, ok := rules[""]
		if !ok {
			rule, ok = rules[e.Service]
		}
		if ok {
			if p.Zone != nil && rule.Timezone == "" {
				rule.zone = p.Zone
			}
			before := *e
			base := asText(attrs)
			rule.apply(e, attrs, now)
			if len(asText(attrs)) > maxField {
				*e = before
				attrs = decodeObject(base)
				attrs["cairn.parser_id"] = rule.id
				attrs["cairn.parser_version"] = rule.version
				e.ParseError = true
				attrs["parse_error"] = true
				attrs["parse_reason"] = "parsed fields exceeded the size limit"
			}
			e.ParserID = rule.id
		}
		if !p.allows(e.Service) {
			return forbidden()
		}
		if b.history {
			attrs["historical_import"] = true
		} else if days := policy.days(e.Service); days > 0 && e.Timestamp.Before(now.AddDate(0, 0, -days)) {
			raw := e.rawTimestamp
			if raw == nil {
				raw = e.Timestamp.Format(time.RFC3339Nano)
			}
			put(attrs, "ts_raw", raw)
			attrs["timestamp_fallback"] = true
			e.Timestamp = now.Truncate(time.Microsecond)
		}
		if !b.history && e.Timestamp.Before(now.Add(-s.lateWindow)) {
			b.late = true
			attrs["cairn.late"] = true
		}
		// Redact after parsing so extracted fields and the raw message
		// receive the same policy. Never mutate routing or deduplication IDs.
		if s.redactOnIngest {
			e.Message = s.redact.mask(e.Message)
			for k, v := range attrs {
				if strings.HasPrefix(k, "cairn.") || k == "source" {
					continue
				}
				if secretField.MatchString(k) {
					attrs[k] = "[redacted]"
				} else {
					attrs[k] = s.redact.clean(v)
				}
			}
			attrs["cairn.redacted"] = true
		}
		e.boundContent(attrs)
		size += len(e.Message) + len(e.Attributes) + len(e.ID) + len(e.Service) + len(e.Trace)
		if size > 2*maxBatch {
			return failure(413, "TOO_LARGE", errExpandedBatch.Error(), "Split the batch")
		}
	}
	b.size = size
	return nil
}
