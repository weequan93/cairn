package main

import "slices"

// A capability is one thing a signed-in console user may do. Endpoints name the
// capability they need; only this file says which roles hold it.
type capability string

const (
	capAccount      capability = "account" // any signed-in account, with or without an organisation
	capRead         capability = "read"    // overview, search, log detail, saved views
	capDownload     capability = "download"
	capIngestConfig capability = "ingest_config" // sources, write keys, parsers, alerts
	capUsageRead    capability = "usage_read"    // the organisation's usage and quota
	capReadKeys     capability = "read_keys"     // AI and human query keys, which take data out
	capDataPolicy   capability = "data_policy"   // retention and deletion
	capAuditRead    capability = "audit_read"
	capMembers      capability = "members" // members other than owners
	capOwners       capability = "owners"
	capBilling      capability = "billing"
	capOrgClose     capability = "org_close"
)

var (
	viewerCapabilities   = []capability{capRead}
	operatorCapabilities = append(slices.Clip(viewerCapabilities), capDownload, capIngestConfig, capUsageRead)
	adminCapabilities    = append(slices.Clip(operatorCapabilities), capReadKeys, capDataPolicy, capAuditRead, capMembers)
	ownerCapabilities    = append(slices.Clip(adminCapabilities), capOwners, capBilling, capOrgClose)

	roleCapabilities = map[string][]capability{
		"viewer": viewerCapabilities, "operator": operatorCapabilities,
		"admin": adminCapabilities, "owner": ownerCapabilities,
	}
)

// capabilities is what p may do in its own organisation. The platform
// administrator is the local account that runs the instance and owns its
// default organisation. Rights over other organisations are not granted here.
func (p principal) capabilities() []capability {
	if p.PlatformAdmin {
		return ownerCapabilities
	}
	return roleCapabilities[p.Type]
}

func (p principal) can(c capability) bool {
	return c == capAccount || slices.Contains(p.capabilities(), c)
}
