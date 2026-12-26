package main

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

func (a *application) controls(mux *http.ServeMux) {
	a.api(mux, "POST /api/v1/login", capRead, a.login)
	a.api(mux, "GET /api/v1/login/oidc", capRead, a.oidcStart)
	a.api(mux, "GET /api/v1/login/oidc/callback", capRead, a.oidcReturn)
	a.api(mux, "GET /api/v1/login/options", capRead, func(http.ResponseWriter, *http.Request) (any, error) {
		return map[string]any{"sso": a.options.OIDC.Issuer != "", "providers": append([]string{}, a.options.OIDC.Providers...), "signup": a.signup(), "terms_url": a.options.TermsURL, "privacy_url": a.options.PrivacyURL, "contact": a.options.Contact, "admin_code": a.options.AdminTOTP != nil}, nil
	})
	a.api(mux, "POST /api/v1/logout", capAccount, a.logout)
	a.api(mux, "GET /api/v1/session", capAccount, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return a.sessionInfo(identity(r.Context())), nil
	})
	a.api(mux, "GET /api/v1/organizations", capAccount, a.organisations)
	a.api(mux, "POST /api/v1/organizations", capAccount, a.createOrganisation)
	a.api(mux, "PUT /api/v1/organization", capOwners, a.renameOrganisation)
	a.api(mux, "POST /api/v1/organizations/{id}/session", capAccount, a.switchOrganisation)
	a.api(mux, "POST /api/v1/organizations/{id}/leave", capAccount, a.leaveOrganisation)
	a.api(mux, "DELETE /api/v1/account", capAccount, a.deleteAccount)
	a.api(mux, "GET /api/v1/account/sessions", capAccount, a.ownSessions)
	a.api(mux, "DELETE /api/v1/account/sessions", capAccount, a.endOwnSessions)
	a.api(mux, "DELETE /api/v1/account/sessions/{id}", capAccount, a.endOwnSessions)
	a.api(mux, "POST /api/v1/invitations/accept", capAccount, a.acceptInvitation)
	a.api(mux, "POST /api/v1/invitations/{id}/decline", capAccount, a.declineInvitation)
	a.api(mux, "GET /api/v1/invitations", capMembers, a.invitations)
	a.api(mux, "POST /api/v1/invitations", capMembers, a.createInvitation)
	a.api(mux, "DELETE /api/v1/invitations/{id}", capMembers, a.revokeInvitation)
	a.api(mux, "GET /api/v1/plan", capUsageRead, a.planInfo)
	a.api(mux, "GET /api/v1/notices", capUsageRead, a.currentNotices)
	a.api(mux, "GET /api/v1/announcements", capAccount, a.currentAnnouncements)
	a.api(mux, "POST /api/v1/terms", capAccount, a.agreeToTerms)
	a.api(mux, "POST /api/v1/billing/checkout", capBilling, a.checkout)
	a.api(mux, "POST /api/v1/billing/portal", capBilling, a.billingPortal)
	mux.HandleFunc("POST /api/v1/billing/stripe", a.stripeWebhook)
	a.api(mux, "GET /api/v1/overview", capRead, a.overview)
	a.api(mux, "GET /api/v1/services", capRead, a.services)
	a.api(mux, "POST /api/v1/assist/filters", capRead, a.suggestFilters)
	a.api(mux, "POST /api/v1/assist/parser", capIngestConfig, a.suggestParser)
	a.api(mux, "POST /api/v1/logs/search", capRead, a.searchLogs)
	a.api(mux, "POST /api/v1/logs/download", capDownload, a.downloadLogs)
	a.api(mux, "GET /api/v1/logs/{id}", capRead, a.logDetail)
	a.api(mux, "GET /api/v1/logs/{id}/payload", capRead, a.logPayload)
	a.api(mux, "GET /api/v1/traces/{id}", capRead, a.traceDetail)
	a.api(mux, "GET /api/v1/audit", capAuditRead, a.auditRecords)
	a.api(mux, "POST /api/v1/deletions/estimate", capDataPolicy, a.estimateDeletion)
	a.api(mux, "POST /api/v1/deletions", capDataPolicy, a.createDeletion)
	a.api(mux, "GET /api/v1/deletions", capDataPolicy, a.deletions)
	a.api(mux, "GET /api/v1/deletions/{id}", capDataPolicy, a.deletions)
	a.api(mux, "GET /api/v1/organization/export", capOrgClose, a.exportData)
	a.api(mux, "POST /api/v1/organization/close", capOrgClose, a.closeOrganisation)
	a.api(mux, "POST /api/v1/organizations/{id}/restore", capAccount, a.restoreOrganisation)
	a.api(mux, "GET /api/v1/usage", capUsageRead, a.usageInfo)
	a.api(mux, "GET /api/v1/quota", capUsageRead, a.tenantQuota)
	a.api(mux, "PUT /api/v1/quota", capUsageRead, platformOnly(a.updateTenantQuota))
	a.api(mux, "GET /api/v1/billing", capRead, platformOnly(a.billing))
	a.api(mux, "GET /api/v1/billing/export", capRead, platformOnly(a.billingCSV))
	a.api(mux, "PUT /api/v1/billing/prices", capRead, platformOnly(a.updateBillingPrice))
	a.api(mux, "GET /api/v1/members", capMembers, a.members)
	a.api(mux, "PUT /api/v1/members/{subject}", capMembers, a.addMember)
	a.api(mux, "DELETE /api/v1/members/{subject}", capMembers, a.removeMember)
	a.api(mux, "GET /api/v1/platform/organizations", capRead, platformOnly(a.platformOrganisations))
	a.api(mux, "POST /api/v1/platform/organizations/{id}/owner", capRead, platformOnly(a.assignOwner))
	a.api(mux, "GET /api/v1/platform/health", capRead, platformOnly(a.platformHealth))
	a.api(mux, "GET /api/v1/platform/audit", capRead, platformOnly(a.platformAudit))
	a.api(mux, "GET /api/v1/platform/accounts", capRead, platformOnly(a.platformAccounts))
	a.api(mux, "PUT /api/v1/platform/accounts", capRead, platformOnly(a.banAccount))
	a.api(mux, "GET /api/v1/platform/announcements", capRead, platformOnly(a.platformAnnouncements))
	a.api(mux, "POST /api/v1/platform/announcements", capRead, platformOnly(a.publishAnnouncement))
	a.api(mux, "DELETE /api/v1/platform/announcements/{id}", capRead, platformOnly(a.withdrawAnnouncement))
	a.api(mux, "GET /api/v1/tenants", capMembers, a.tenants)
	a.api(mux, "POST /api/v1/tenants", capMembers, a.createTenant)
	a.api(mux, "PUT /api/v1/tenants/{id}", capMembers, a.updateTenant)
	a.api(mux, "GET /api/v1/alerts", capIngestConfig, a.alertRules)
	a.api(mux, "POST /api/v1/alerts", capIngestConfig, a.createAlertRule)
	a.api(mux, "PUT /api/v1/alerts/{id}", capIngestConfig, a.updateAlertRule)
	a.api(mux, "DELETE /api/v1/alerts/{id}", capIngestConfig, a.deleteAlertRule)
	a.api(mux, "GET /api/v1/alerts/events", capIngestConfig, a.alertEvents)
	a.api(mux, "POST /api/v1/alerts/{id}/evaluate", capIngestConfig, a.evaluateAlertHTTP)
	a.api(mux, "POST /api/v1/alerts/{id}/test", capIngestConfig, a.testAlertRule)
	a.api(mux, "GET /api/v1/storage", capRead, platformOnly(a.storageInfo))
	a.api(mux, "POST /api/v1/parsers/detect", capIngestConfig, a.parserDetect)
	a.api(mux, "POST /api/v1/parsers/preview", capIngestConfig, a.parserPreview)
	a.api(mux, "GET /api/v1/parsers", capIngestConfig, a.parsers)
	a.api(mux, "GET /api/v1/parsers/{id}", capIngestConfig, a.parsers)
	a.api(mux, "GET /api/v1/parsers/{id}/failures", capIngestConfig, a.parserFailures)
	a.api(mux, "POST /api/v1/parsers", capIngestConfig, a.saveParser)
	a.api(mux, "PUT /api/v1/parsers/{id}", capIngestConfig, a.saveParser)
	a.api(mux, "DELETE /api/v1/parsers/{id}", capIngestConfig, a.removeParser)
	a.api(mux, "POST /api/v1/parsers/{id}/backtest", capIngestConfig, a.backtest)
	a.api(mux, "POST /api/v1/parsers/{id}/reparse", capIngestConfig, a.reparse)
	a.api(mux, "POST /api/v1/parsers/{id}/{action}", capIngestConfig, a.changeParser)
	a.api(mux, "POST /api/v1/storage/test", capRead, platformOnly(a.testStorage))
	a.api(mux, "PUT /api/v1/storage/price", capRead, platformOnly(a.updatePrice))
	a.api(mux, "GET /api/v1/retention", capDataPolicy, a.getRetention)
	a.api(mux, "PUT /api/v1/retention", capDataPolicy, a.putRetention)
	a.api(mux, "GET /api/v1/sources", capIngestConfig, a.sources)
	a.api(mux, "POST /api/v1/sources", capIngestConfig, a.createSource)
	a.api(mux, "PUT /api/v1/sources/{id}/timezone", capIngestConfig, a.sourceZone)
	a.api(mux, "POST /api/v1/sources/{id}/reissue", capIngestConfig, a.reissueSource)
	a.api(mux, "DELETE /api/v1/sources/{id}", capIngestConfig, a.deleteSource)
	a.api(mux, "GET /api/v1/sources/{id}/first-log", capIngestConfig, a.firstLog)
	a.api(mux, "GET /api/v1/sources/{id}/failures", capIngestConfig, a.sourceFailures)
	a.api(mux, "GET /api/v1/keys", capIngestConfig, a.keys)
	a.api(mux, "POST /api/v1/keys", capIngestConfig, a.createKey)
	a.api(mux, "POST /api/v1/keys/{id}/rotate", capIngestConfig, a.rotateKey)
	a.api(mux, "POST /api/v1/keys/{id}/revoke", capIngestConfig, a.revokeKey)
	a.api(mux, "PUT /api/v1/keys/{id}/limit", capIngestConfig, a.keyLimit)
	a.api(mux, "GET /api/v1/keys/{id}/usage", capIngestConfig, a.keyUsage)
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
	size, kept, days := 0, 0, 0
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
		// A key for certain services names them, so those are meant.
		if len(p.Services) == 0 {
			ok, first := s.admitService(p.TenantID, e.Service)
			if first {
				if err := s.recordNotice(tenantOrDefault(p.TenantID), "services_full", usageMonth(now), now); err != nil {
					return err
				}
			}
			if !ok {
				put(attrs, "service_raw", e.Service)
				e.Service = otherServices
			}
		}
		if b.history {
			// Storing it would only charge for a log that maintenance removes.
			if limit := policy.days(e.Service); expired(e.Timestamp, limit, now) {
				b.Expired++
				days = limit
				continue
			}
			attrs["historical_import"] = true
		} else if days := policy.days(e.Service); days > 0 && e.Timestamp.Before(now.AddDate(0, 0, -days)) {
			raw := e.rawTimestamp
			if raw == nil {
				raw = e.Timestamp.Format(time.RFC3339Nano)
			}
			put(attrs, "ts_raw", raw)
			attrs["timestamp_fallback"] = true
			e.Timestamp = now.Truncate(time.Microsecond)
			e.rawTimestamp = raw
		}
		if e.Timestamp.After(now.Add(timesAhead)) {
			b.ahead = true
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
		if size > maxExpanded {
			return failure(413, "TOO_LARGE", errExpandedBatch.Error(), "Split the batch")
		}
		e.line = i
		b.events[kept] = *e
		kept++
	}
	b.events = b.events[:kept]
	if b.Expired > 0 {
		b.Rejected += b.Expired
		b.Errors = append(b.Errors, fmt.Sprintf("%d records are older than the retention of %d days and were not imported", b.Expired, days))
	}
	b.size = size
	return nil
}
