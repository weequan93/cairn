-- Times in the catalog are UTC Unix milliseconds. The Parquet timestamp
-- remains a UTC TIMESTAMP with microsecond precision.
CREATE TABLE IF NOT EXISTS tenants (
    id TEXT PRIMARY KEY, name TEXT NOT NULL, created_at INTEGER NOT NULL,
    status TEXT NOT NULL DEFAULT 'active'
);
INSERT OR IGNORE INTO tenants(id,name,created_at) VALUES('tenant_default','Default',unixepoch()*1000);
CREATE TABLE IF NOT EXISTS tenant_memberships (
    tenant_id TEXT NOT NULL REFERENCES tenants(id), subject TEXT NOT NULL,
    role TEXT NOT NULL CHECK(role IN ('owner','admin','operator','viewer')),
    created_at INTEGER NOT NULL, PRIMARY KEY(tenant_id,subject)
);
INSERT OR IGNORE INTO tenant_memberships(tenant_id,subject,role,created_at) VALUES('tenant_default','admin','owner',unixepoch()*1000);
CREATE TABLE IF NOT EXISTS tenant_quotas (
    tenant_id TEXT PRIMARY KEY REFERENCES tenants(id),
    events_monthly INTEGER NOT NULL DEFAULT 0,
    bytes_monthly INTEGER NOT NULL DEFAULT 0,
    queries_monthly INTEGER NOT NULL DEFAULT 0,
    events_soft_percent INTEGER NOT NULL DEFAULT 80,
    bytes_soft_percent INTEGER NOT NULL DEFAULT 80,
    queries_soft_percent INTEGER NOT NULL DEFAULT 80,
    updated_at INTEGER NOT NULL
);
INSERT OR IGNORE INTO tenant_quotas(tenant_id,updated_at) VALUES('tenant_default',unixepoch()*1000);
CREATE TABLE IF NOT EXISTS billing_prices (
    tenant_id TEXT NOT NULL REFERENCES tenants(id), month TEXT NOT NULL,
    metric TEXT NOT NULL, unit_price REAL NOT NULL, created_at INTEGER NOT NULL,
    PRIMARY KEY(tenant_id,month,metric)
);
CREATE TABLE IF NOT EXISTS billing_price_versions (
    id INTEGER PRIMARY KEY AUTOINCREMENT, tenant_id TEXT NOT NULL REFERENCES tenants(id),
    month TEXT NOT NULL, metric TEXT NOT NULL, unit_price REAL NOT NULL, created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS billing_price_versions_lookup ON billing_price_versions(tenant_id,month,metric,created_at,id);
CREATE TABLE IF NOT EXISTS settings (
    name TEXT PRIMARY KEY, value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS writer_leases (
    id INTEGER PRIMARY KEY CHECK(id=1), epoch INTEGER NOT NULL,
    owner TEXT NOT NULL, acquired_at INTEGER NOT NULL, heartbeat_at INTEGER NOT NULL
);
INSERT OR IGNORE INTO writer_leases(id,epoch,owner,acquired_at,heartbeat_at) VALUES(1,0,'',0,0);
CREATE TABLE IF NOT EXISTS segments (
    id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), received_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS files (
    path TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), segment TEXT NOT NULL REFERENCES segments(id),
    service TEXT NOT NULL, min_us INTEGER NOT NULL, max_us INTEGER NOT NULL,
    metadata TEXT NOT NULL, uploaded_at INTEGER NOT NULL DEFAULT 0,
    retired_at INTEGER NOT NULL DEFAULT 0, replacement TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS files_by_hour ON files(retired_at,service,min_us,max_us);
CREATE INDEX IF NOT EXISTS files_by_segment ON files(segment);
CREATE TABLE IF NOT EXISTS recent_by_tenant (
    -- Final ordinal and a sequence of 16-byte tagged fingerprints, see recent.go.
    tenant_id TEXT NOT NULL REFERENCES tenants(id), seq INTEGER NOT NULL,
    fingerprints BLOB NOT NULL CHECK (length(fingerprints)%16=0), PRIMARY KEY(tenant_id,seq)
);
CREATE TABLE IF NOT EXISTS recent (
    -- Written by earlier versions for all organisations together. Final ordinal and a sequence of 33-byte tagged SHA-256 fingerprints.
    seq INTEGER PRIMARY KEY, fingerprints BLOB NOT NULL CHECK (length(fingerprints)%33=0)
);
CREATE TABLE IF NOT EXISTS traffic (
    minute INTEGER NOT NULL, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), source_id TEXT NOT NULL,
    accepted INTEGER NOT NULL, errors INTEGER NOT NULL, failed INTEGER NOT NULL,
    raw_bytes INTEGER NOT NULL, compressed_bytes INTEGER NOT NULL,
    PRIMARY KEY(minute,source_id,tenant_id)
);
CREATE TABLE IF NOT EXISTS parser_traffic (
    minute INTEGER NOT NULL, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), parser_id TEXT NOT NULL,
    accepted INTEGER NOT NULL, failed INTEGER NOT NULL,
    PRIMARY KEY(parser_id,minute,tenant_id)
);
CREATE TABLE IF NOT EXISTS sources (
    id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), name TEXT NOT NULL, scenario TEXT NOT NULL,
    service TEXT NOT NULL, env TEXT NOT NULL, token_id TEXT NOT NULL,
    timezone TEXT NOT NULL DEFAULT 'UTC',
    created_at INTEGER NOT NULL, last_seen_at INTEGER NOT NULL DEFAULT 0,
    first_log TEXT NOT NULL DEFAULT '', first_at INTEGER NOT NULL DEFAULT 0, UNIQUE(tenant_id,name)
);
CREATE TABLE IF NOT EXISTS api_keys (
    id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), name TEXT NOT NULL, type TEXT NOT NULL,
    prefix TEXT NOT NULL, last4 TEXT NOT NULL, hash TEXT NOT NULL UNIQUE,
    services TEXT NOT NULL, origins TEXT NOT NULL DEFAULT '[]', since INTEGER NOT NULL DEFAULT 0,
    since_days INTEGER NOT NULL DEFAULT 0, rate_limit INTEGER NOT NULL,
    created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL DEFAULT 0,
    source_id TEXT NOT NULL DEFAULT '', revoked_at INTEGER NOT NULL DEFAULT 0,
    rotated_from TEXT NOT NULL DEFAULT '', grace_until INTEGER NOT NULL DEFAULT 0,
    last_used_at INTEGER NOT NULL DEFAULT 0, last_ip TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS keys_by_source ON api_keys(source_id);
CREATE TABLE IF NOT EXISTS key_usage (
    key_id TEXT NOT NULL, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), minute INTEGER NOT NULL, source_ip TEXT NOT NULL,
    calls INTEGER NOT NULL, PRIMARY KEY(key_id, tenant_id, minute, source_ip)
);
CREATE TABLE IF NOT EXISTS parsers (
    id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), name TEXT NOT NULL, service TEXT NOT NULL,
    source_id TEXT NOT NULL, current_version INTEGER NOT NULL,
    active_version INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL, UNIQUE(tenant_id,name)
);
CREATE TABLE IF NOT EXISTS parser_versions (
    parser_id TEXT NOT NULL REFERENCES parsers(id) ON DELETE CASCADE, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id),
    version INTEGER NOT NULL, spec TEXT NOT NULL, created_at INTEGER NOT NULL,
    tested INTEGER NOT NULL DEFAULT 0, passed INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(parser_id,version)
);
CREATE TABLE IF NOT EXISTS deletions (
    id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), predicate TEXT NOT NULL, status TEXT NOT NULL,
    created_by TEXT NOT NULL, created_at INTEGER NOT NULL, hidden_at INTEGER NOT NULL,
    completed_at INTEGER NOT NULL DEFAULT 0, matched_files INTEGER NOT NULL,
    matched_bytes INTEGER NOT NULL, matched_rows INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS deletion_files (
    deletion_id TEXT NOT NULL REFERENCES deletions(id), tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), path TEXT NOT NULL,
    hidden_ids TEXT NOT NULL, PRIMARY KEY(deletion_id,path)
);
CREATE TABLE IF NOT EXISTS audit_log (
    id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), ts INTEGER NOT NULL, actor TEXT NOT NULL,
    action TEXT NOT NULL, object TEXT NOT NULL, detail TEXT NOT NULL,
    source_ip TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS audit_by_action ON audit_log(action,ts);
CREATE INDEX IF NOT EXISTS audit_by_actor ON audit_log(actor,ts);
CREATE TABLE IF NOT EXISTS usage_events (
    id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id),
    occurred_at INTEGER NOT NULL, metric TEXT NOT NULL, quantity INTEGER NOT NULL,
    source TEXT NOT NULL, UNIQUE(tenant_id, occurred_at, metric, source)
);
CREATE INDEX IF NOT EXISTS usage_by_tenant_time ON usage_events(tenant_id, occurred_at, metric);
CREATE TABLE IF NOT EXISTS alert_rules (
    id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id),
    name TEXT NOT NULL, metric TEXT NOT NULL, window_minutes INTEGER NOT NULL,
    threshold INTEGER NOT NULL, recovery INTEGER NOT NULL DEFAULT 0,
    cooldown_minutes INTEGER NOT NULL DEFAULT 15, severity TEXT NOT NULL DEFAULT 'warning',
    enabled INTEGER NOT NULL DEFAULT 1, webhook_url TEXT NOT NULL DEFAULT '', webhook_secret TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL, UNIQUE(tenant_id,name)
);
CREATE TABLE IF NOT EXISTS alert_events (
    id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id),
    rule_id TEXT NOT NULL REFERENCES alert_rules(id), state TEXT NOT NULL,
    value INTEGER NOT NULL, occurred_at INTEGER NOT NULL, detail TEXT NOT NULL DEFAULT '',
    UNIQUE(tenant_id,rule_id,state,occurred_at)
);
CREATE INDEX IF NOT EXISTS alerts_by_tenant ON alert_rules(tenant_id,enabled);
CREATE TABLE IF NOT EXISTS alert_deliveries (
    event_id TEXT PRIMARY KEY REFERENCES alert_events(id), tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id),
    attempts INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT 'pending', last_error TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL
);
PRAGMA user_version = 18;
