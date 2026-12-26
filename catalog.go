package main

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/sys/unix"
)

func tenantOrDefault(tenant string) string {
	if tenant == "" {
		return "tenant_default"
	}
	return tenant
}

//go:embed schema.sql
var catalogSchema string

// Maintenance opens the writer for recovery and migrations. Before doing that,
// distinguish a real empty project from a path typo or an unrelated SQLite DB.
func existingStore(ctx context.Context, dir string, requireArchive bool) error {
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	path := filepath.Join(root, "catalog.sqlite")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if _, markerErr := os.Stat(filepath.Join(root, ".catalog-v1")); markerErr == nil {
			return errors.New("catalog missing: restore the SQLite backup before opening this directory")
		}
		// Only a real pre-catalog manifest can authorize the legacy migration.
		if !requireArchive && !strings.ContainsAny(root, "*?[]") {
			entries, readErr := os.ReadDir(filepath.Join(root, "segments"))
			if readErr != nil && !os.IsNotExist(readErr) {
				return readErr
			}
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				path := filepath.Join(root, "segments", entry.Name(), "manifest.json")
				if m, e := os.Lstat(path); e == nil && m.Mode().IsRegular() && m.Size() > 0 {
					raw, err := os.ReadFile(path)
					if err != nil {
						return err
					}
					var legacy manifest
					if json.Unmarshal(raw, &legacy) == nil && len(legacy.Files) != 0 && validatePart(entry.Name(), legacy.Files[0]) == nil {
						return nil
					}
				}
			}
		}
		return fmt.Errorf("no Cairn catalog at %q, check -data", root)
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() < 512 {
		return fmt.Errorf("invalid catalog at %q", path)
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_query_only=on"}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	var version, tables int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('files','segments','settings','audit_log')").Scan(&tables); err != nil {
		return err
	}
	if version < 1 || tables != 4 {
		return fmt.Errorf("unrecognized Cairn catalog at %q", path)
	}
	if requireArchive {
		var bound bool
		if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM settings WHERE name='archive_target')").Scan(&bound); err != nil {
			return err
		}
		if !bound {
			return errors.New("local catalog has no archive, check -config before maintenance")
		}
	}
	return nil
}

func inTx(db *sql.DB, f func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type executor interface {
	Exec(string, ...any) (sql.Result, error)
}

func setSetting(db executor, name string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = db.Exec("INSERT OR REPLACE INTO settings(name,value) VALUES(?,?)", name, string(raw))
	return err
}

func (s *store) setting(name string, out any) error {
	var v string
	err := s.catalog.QueryRow("SELECT value FROM settings WHERE name=?", name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(v), out)
}

// SQLite derives journal permissions from the main file. Reserve the file
// before opening SQLite so that even its first write is owner-only. Old
// catalogs can have mode 0644 when created by a previous release.
func privateCatalog(path string, fresh bool) error {
	flags := os.O_CREATE | os.O_RDWR | unix.O_NOFOLLOW
	if fresh {
		flags |= os.O_EXCL
	}
	file, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("expected a regular SQLite catalog")
	}
	if err == nil && info.Mode().Perm()&0077 != 0 {
		err = file.Chmod(0600)
	}
	return errors.Join(err, file.Close())
}

func (s *store) openCatalog() error {
	dbpath := s.path("catalog.sqlite")
	marker := s.path(".catalog-v1")
	_, marked := os.Stat(marker)
	if _, err := os.Stat(dbpath); os.IsNotExist(err) && marked == nil {
		return errors.New("catalog missing: restore the SQLite backup before opening this directory")
	}
	if err := privateCatalog(dbpath, false); err != nil {
		return err
	}
	u := url.URL{Scheme: "file", Path: dbpath}
	db, err := sql.Open("sqlite3", u.String()+"?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL&_synchronous=FULL&_txlock=immediate")
	if err != nil {
		return err
	}
	s.catalog = db
	// One short SQLite transaction at a time. No network or DuckDB I/O inside a transaction.
	db.SetMaxOpenConns(1)
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > 18 {
		return fmt.Errorf("unsupported catalog schema v%d", version)
	}
	// Older 0.2.x catalogs may advertise the alert migration version while
	// lacking the base tables. Create the dependency before any later ALTER or
	// usage migration so upgrades remain order-independent.
	if version > 0 {
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS alert_rules(id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default', name TEXT NOT NULL, metric TEXT NOT NULL, window_minutes INTEGER NOT NULL, threshold INTEGER NOT NULL, recovery INTEGER NOT NULL DEFAULT 0, cooldown_minutes INTEGER NOT NULL DEFAULT 15, severity TEXT NOT NULL DEFAULT 'warning', enabled INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL, UNIQUE(tenant_id,name)); CREATE TABLE IF NOT EXISTS alert_events(id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default', rule_id TEXT NOT NULL, state TEXT NOT NULL, value INTEGER NOT NULL, occurred_at INTEGER NOT NULL, detail TEXT NOT NULL DEFAULT '', UNIQUE(tenant_id,rule_id,state,occurred_at))`); err != nil {
			return err
		}
	}
	if version == 1 {
		if err = inTx(db, func(tx *sql.Tx) error {
			_, err := tx.Exec("ALTER TABLE files ADD COLUMN replacement TEXT NOT NULL DEFAULT ''; PRAGMA user_version=2")
			return err
		}); err != nil {
			return err
		}
	}
	if version == 1 || version == 2 {
		if err = inTx(db, func(tx *sql.Tx) error {
			_, err := tx.Exec("ALTER TABLE api_keys ADD COLUMN origins TEXT NOT NULL DEFAULT '[]'; PRAGMA user_version=3")
			return err
		}); err != nil {
			return err
		}
	}
	// Migrate before accepting writes. upgradeRecent also executes the
	// current schema, so both changes must commit together for v1-v3.
	if version > 0 && version < 6 {
		if err = inTx(db, func(tx *sql.Tx) error {
			var hasZone bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('sources') WHERE name='timezone')").Scan(&hasZone); err != nil {
				return err
			}
			if !hasZone {
				if _, err := tx.Exec("ALTER TABLE sources ADD COLUMN timezone TEXT NOT NULL DEFAULT 'UTC'"); err != nil {
					return err
				}
			}
			if version < 4 {
				return upgradeRecent(tx)
			}
			_, err := tx.Exec(catalogSchema)
			return err
		}); err != nil {
			return err
		}
	}
	if version == 0 {
		if marked == nil {
			return errors.New("catalog is empty: restore the SQLite backup")
		}
		if err = inTx(db, func(tx *sql.Tx) error {
			if _, err := tx.Exec(catalogSchema); err != nil {
				return err
			}
			return s.importLegacy(tx)
		}); err != nil {
			return err
		}
	}
	if version > 0 && version < 7 {
		if err = inTx(db, func(tx *sql.Tx) error {
			if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS tenants(id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, created_at INTEGER NOT NULL, status TEXT NOT NULL DEFAULT 'active');
INSERT OR IGNORE INTO tenants(id,name,created_at) VALUES('tenant_default','Default',unixepoch()*1000);`); err != nil {
				return err
			}
			for _, table := range []string{"segments", "files", "traffic", "parser_traffic", "sources", "api_keys", "key_usage", "parsers", "parser_versions", "deletions", "deletion_files", "audit_log"} {
				var exists bool
				if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name='tenant_id')", table).Scan(&exists); err != nil {
					return err
				}
				if !exists {
					if _, err := tx.Exec("ALTER TABLE " + table + " ADD COLUMN tenant_id TEXT NOT NULL DEFAULT 'tenant_default'"); err != nil {
						return err
					}
				}
			}
			if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS usage_events(id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default', occurred_at INTEGER NOT NULL, metric TEXT NOT NULL, quantity INTEGER NOT NULL, source TEXT NOT NULL, UNIQUE(tenant_id, occurred_at, metric, source)); CREATE INDEX IF NOT EXISTS usage_by_tenant_time ON usage_events(tenant_id, occurred_at, metric)`); err != nil {
				return err
			}
			if _, err := tx.Exec("CREATE INDEX IF NOT EXISTS tenants_by_status ON tenants(status); CREATE INDEX IF NOT EXISTS audit_by_tenant ON audit_log(tenant_id,ts); PRAGMA user_version=7"); err != nil {
				return err
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if version > 0 && version < 8 {
		if err = inTx(db, func(tx *sql.Tx) error {
			_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS writer_leases(id INTEGER PRIMARY KEY CHECK(id=1), epoch INTEGER NOT NULL, owner TEXT NOT NULL, acquired_at INTEGER NOT NULL, heartbeat_at INTEGER NOT NULL);
INSERT OR IGNORE INTO writer_leases(id,epoch,owner,acquired_at,heartbeat_at) VALUES(1,0,'',0,0); PRAGMA user_version=8`)
			return err
		}); err != nil {
			return err
		}
	}
	if version > 0 && version < 9 {
		if err = inTx(db, func(tx *sql.Tx) error {
			_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS tenant_quotas(tenant_id TEXT PRIMARY KEY REFERENCES tenants(id), events_monthly INTEGER NOT NULL DEFAULT 0, bytes_monthly INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL);
INSERT OR IGNORE INTO tenant_quotas(tenant_id,updated_at) VALUES('tenant_default',unixepoch()*1000); PRAGMA user_version=9`)
			return err
		}); err != nil {
			return err
		}
	}
	if version > 0 && version < 10 {
		if err = inTx(db, func(tx *sql.Tx) error {
			_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS billing_prices(tenant_id TEXT NOT NULL, month TEXT NOT NULL, metric TEXT NOT NULL, unit_price REAL NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY(tenant_id,month,metric)); PRAGMA user_version=10`)
			return err
		}); err != nil {
			return err
		}
	}
	if version > 0 && version < 11 {
		if err = inTx(db, func(tx *sql.Tx) error {
			if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS alert_rules(id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default', name TEXT NOT NULL, metric TEXT NOT NULL, window_minutes INTEGER NOT NULL, threshold INTEGER NOT NULL, recovery INTEGER NOT NULL DEFAULT 0, cooldown_minutes INTEGER NOT NULL DEFAULT 15, severity TEXT NOT NULL DEFAULT 'warning', enabled INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL, UNIQUE(tenant_id,name)); CREATE TABLE IF NOT EXISTS alert_events(id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default', rule_id TEXT NOT NULL, state TEXT NOT NULL, value INTEGER NOT NULL, occurred_at INTEGER NOT NULL, detail TEXT NOT NULL DEFAULT '', UNIQUE(tenant_id,rule_id,state,occurred_at))`); err != nil {
				return err
			}
			if _, err := tx.Exec("ALTER TABLE alert_rules ADD COLUMN webhook_url TEXT NOT NULL DEFAULT ''"); err != nil && !strings.Contains(err.Error(), "duplicate column") {
				return err
			}
			if _, err := tx.Exec("ALTER TABLE alert_rules ADD COLUMN webhook_secret TEXT NOT NULL DEFAULT ''"); err != nil && !strings.Contains(err.Error(), "duplicate column") {
				return err
			}
			_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS alert_deliveries(event_id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default', attempts INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT 'pending', last_error TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL); PRAGMA user_version=11`)
			return err
		}); err != nil {
			return err
		}
	}
	if version > 0 && version < 12 {
		if err = inTx(db, func(tx *sql.Tx) error {
			_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS tenant_memberships(tenant_id TEXT NOT NULL, subject TEXT NOT NULL, role TEXT NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY(tenant_id,subject)); INSERT OR IGNORE INTO tenant_memberships(tenant_id,subject,role,created_at) VALUES('tenant_default','admin','owner',unixepoch()*1000); PRAGMA user_version=12`)
			return err
		}); err != nil {
			return err
		}
	}
	if version > 0 && version < 13 {
		if err = inTx(db, func(tx *sql.Tx) error {
			var beforeTraffic, beforeParser int
			if err := tx.QueryRow("SELECT count(*) FROM traffic").Scan(&beforeTraffic); err != nil {
				return err
			}
			if err := tx.QueryRow("SELECT count(*) FROM parser_traffic").Scan(&beforeParser); err != nil {
				return err
			}
			if _, err := tx.Exec(`CREATE TABLE traffic_v13 (
 minute INTEGER NOT NULL, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), source_id TEXT NOT NULL,
 accepted INTEGER NOT NULL, errors INTEGER NOT NULL, failed INTEGER NOT NULL, raw_bytes INTEGER NOT NULL, compressed_bytes INTEGER NOT NULL,
 PRIMARY KEY(minute,source_id,tenant_id));
INSERT INTO traffic_v13(minute,tenant_id,source_id,accepted,errors,failed,raw_bytes,compressed_bytes)
 SELECT minute,COALESCE(tenant_id,'tenant_default'),source_id,accepted,errors,failed,raw_bytes,compressed_bytes FROM traffic;
CREATE TABLE parser_traffic_v13 (
 minute INTEGER NOT NULL, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), parser_id TEXT NOT NULL,
 accepted INTEGER NOT NULL, failed INTEGER NOT NULL, PRIMARY KEY(parser_id,minute,tenant_id));
INSERT INTO parser_traffic_v13(minute,tenant_id,parser_id,accepted,failed)
 SELECT minute,COALESCE(tenant_id,'tenant_default'),parser_id,accepted,failed FROM parser_traffic;
DROP TABLE traffic;
DROP TABLE parser_traffic;
ALTER TABLE traffic_v13 RENAME TO traffic;
ALTER TABLE parser_traffic_v13 RENAME TO parser_traffic;
CREATE INDEX traffic_by_tenant_time ON traffic(tenant_id,minute,source_id);
CREATE INDEX parser_traffic_by_tenant_time ON parser_traffic(tenant_id,minute,parser_id);
PRAGMA user_version=13`); err != nil {
				return err
			}
			var afterTraffic, afterParser int
			if err := tx.QueryRow("SELECT count(*) FROM traffic").Scan(&afterTraffic); err != nil {
				return err
			}
			if err := tx.QueryRow("SELECT count(*) FROM parser_traffic").Scan(&afterParser); err != nil {
				return err
			}
			if beforeTraffic != afterTraffic || beforeParser != afterParser {
				return fmt.Errorf("tenant metric migration changed row counts: traffic %d/%d parser_traffic %d/%d", beforeTraffic, afterTraffic, beforeParser, afterParser)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if version > 0 && version < 14 {
		if err = inTx(db, func(tx *sql.Tx) error {
			if _, err := tx.Exec(`CREATE TABLE key_usage_v14 (
 key_id TEXT NOT NULL, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), minute INTEGER NOT NULL, source_ip TEXT NOT NULL,
 calls INTEGER NOT NULL, PRIMARY KEY(key_id,tenant_id,minute,source_ip));
INSERT INTO key_usage_v14(key_id,tenant_id,minute,source_ip,calls)
 SELECT key_id,COALESCE(tenant_id,'tenant_default'),minute,source_ip,calls FROM key_usage;
DROP TABLE key_usage;
ALTER TABLE key_usage_v14 RENAME TO key_usage;
PRAGMA user_version=14`); err != nil {
				return err
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if version > 0 && version < 15 {
		if err = inTx(db, func(tx *sql.Tx) error {
			if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS billing_price_versions(
 id INTEGER PRIMARY KEY AUTOINCREMENT, tenant_id TEXT NOT NULL REFERENCES tenants(id), month TEXT NOT NULL,
 metric TEXT NOT NULL, unit_price REAL NOT NULL, created_at INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS billing_price_versions_lookup ON billing_price_versions(tenant_id,month,metric,created_at,id);
INSERT INTO billing_price_versions(tenant_id,month,metric,unit_price,created_at)
 SELECT tenant_id,month,metric,unit_price,created_at FROM billing_prices
 WHERE NOT EXISTS (SELECT 1 FROM billing_price_versions v WHERE v.tenant_id=billing_prices.tenant_id AND v.month=billing_prices.month AND v.metric=billing_prices.metric AND v.created_at=billing_prices.created_at);
PRAGMA user_version=15`); err != nil {
				return err
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if version > 0 && version < 16 {
		if err = inTx(db, func(tx *sql.Tx) error {
			if _, err := tx.Exec(`
CREATE TABLE sources_v16 (
 id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), name TEXT NOT NULL,
 scenario TEXT NOT NULL, service TEXT NOT NULL, env TEXT NOT NULL, token_id TEXT NOT NULL,
 timezone TEXT NOT NULL DEFAULT 'UTC', created_at INTEGER NOT NULL, last_seen_at INTEGER NOT NULL DEFAULT 0,
 first_log TEXT NOT NULL DEFAULT '', first_at INTEGER NOT NULL DEFAULT 0, UNIQUE(tenant_id,name));
INSERT INTO sources_v16 SELECT id,tenant_id,name,scenario,service,env,token_id,timezone,created_at,last_seen_at,first_log,first_at FROM sources;
DROP TABLE sources;
ALTER TABLE sources_v16 RENAME TO sources;

ALTER TABLE parsers RENAME TO parsers_old_v16;
ALTER TABLE parser_versions RENAME TO parser_versions_old_v16;
CREATE TABLE parsers_v16 (
 id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES tenants(id), name TEXT NOT NULL,
 service TEXT NOT NULL, source_id TEXT NOT NULL, current_version INTEGER NOT NULL,
 active_version INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL, UNIQUE(tenant_id,name));
INSERT INTO parsers_v16 SELECT id,tenant_id,name,service,source_id,current_version,active_version,updated_at FROM parsers_old_v16;
CREATE TABLE parser_versions_v16 (
 parser_id TEXT NOT NULL, tenant_id TEXT NOT NULL DEFAULT 'tenant_default' REFERENCES parsers(id) ON DELETE CASCADE, version INTEGER NOT NULL,
 spec TEXT NOT NULL, created_at INTEGER NOT NULL, tested INTEGER NOT NULL DEFAULT 0, passed INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(parser_id,version));
ALTER TABLE parsers_v16 RENAME TO parsers;
INSERT INTO parser_versions_v16 SELECT parser_id,tenant_id,version,spec,created_at,tested,passed FROM parser_versions_old_v16;
ALTER TABLE parser_versions_v16 RENAME TO parser_versions;
DROP TABLE parser_versions_old_v16;
DROP TABLE parsers_old_v16;
PRAGMA user_version=16`); err != nil {
				return err
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if version > 0 && version < 17 {
		if err = inTx(db, func(tx *sql.Tx) error {
			_, err := tx.Exec(`ALTER TABLE tenant_quotas ADD COLUMN queries_monthly INTEGER NOT NULL DEFAULT 0; PRAGMA user_version=17`)
			if err != nil && !strings.Contains(err.Error(), "duplicate column") {
				return err
			}
			_, err = tx.Exec("PRAGMA user_version=17")
			return err
		}); err != nil {
			return err
		}
	}
	if version > 0 && version < 18 {
		if err = inTx(db, func(tx *sql.Tx) error {
			for _, column := range []string{"events_soft_percent", "bytes_soft_percent", "queries_soft_percent"} {
				if _, err := tx.Exec("ALTER TABLE tenant_quotas ADD COLUMN " + column + " INTEGER NOT NULL DEFAULT 80"); err != nil && !strings.Contains(err.Error(), "duplicate column") {
					return err
				}
			}
			_, err := tx.Exec("PRAGMA user_version=18")
			return err
		}); err != nil {
			return err
		}
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS usage_events(id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default', occurred_at INTEGER NOT NULL, metric TEXT NOT NULL, quantity INTEGER NOT NULL, source TEXT NOT NULL, UNIQUE(tenant_id, occurred_at, metric, source)); CREATE INDEX IF NOT EXISTS usage_by_tenant_time ON usage_events(tenant_id, occurred_at, metric); CREATE TABLE IF NOT EXISTS tenant_memberships(tenant_id TEXT NOT NULL, subject TEXT NOT NULL, role TEXT NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY(tenant_id,subject)); INSERT OR IGNORE INTO tenant_memberships(tenant_id,subject,role,created_at) VALUES('tenant_default','admin', 'owner',unixepoch()*1000); CREATE TABLE IF NOT EXISTS billing_price_versions(id INTEGER PRIMARY KEY AUTOINCREMENT, tenant_id TEXT NOT NULL REFERENCES tenants(id), month TEXT NOT NULL, metric TEXT NOT NULL, unit_price REAL NOT NULL, created_at INTEGER NOT NULL); CREATE INDEX IF NOT EXISTS billing_price_versions_lookup ON billing_price_versions(tenant_id,month,metric,created_at,id); INSERT INTO billing_price_versions(tenant_id,month,metric,unit_price,created_at) SELECT tenant_id,month,metric,unit_price,created_at FROM billing_prices WHERE NOT EXISTS (SELECT 1 FROM billing_price_versions v WHERE v.tenant_id=billing_prices.tenant_id AND v.month=billing_prices.month AND v.metric=billing_prices.metric AND v.created_at=billing_prices.created_at); ALTER TABLE tenant_quotas ADD COLUMN queries_monthly INTEGER NOT NULL DEFAULT 0; ALTER TABLE tenant_quotas ADD COLUMN events_soft_percent INTEGER NOT NULL DEFAULT 80; ALTER TABLE tenant_quotas ADD COLUMN bytes_soft_percent INTEGER NOT NULL DEFAULT 80; ALTER TABLE tenant_quotas ADD COLUMN queries_soft_percent INTEGER NOT NULL DEFAULT 80`); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		return err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS alert_rules(id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default', name TEXT NOT NULL, metric TEXT NOT NULL, window_minutes INTEGER NOT NULL, threshold INTEGER NOT NULL, recovery INTEGER NOT NULL DEFAULT 0, cooldown_minutes INTEGER NOT NULL DEFAULT 15, severity TEXT NOT NULL DEFAULT 'warning', enabled INTEGER NOT NULL DEFAULT 1, webhook_url TEXT NOT NULL DEFAULT '', webhook_secret TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, UNIQUE(tenant_id,name)); CREATE TABLE IF NOT EXISTS alert_events(id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default', rule_id TEXT NOT NULL, state TEXT NOT NULL, value INTEGER NOT NULL, occurred_at INTEGER NOT NULL, detail TEXT NOT NULL DEFAULT '', UNIQUE(tenant_id,rule_id,state,occurred_at)); CREATE INDEX IF NOT EXISTS alerts_by_tenant ON alert_rules(tenant_id,enabled); CREATE TABLE IF NOT EXISTS alert_deliveries(event_id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL DEFAULT 'tenant_default', attempts INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT 'pending', last_error TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	// Added without raising the schema version: an older binary ignores them.
	if _, err := db.Exec(recentSchema); err != nil {
		return err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS users(subject TEXT PRIMARY KEY, email TEXT NOT NULL, created_at INTEGER NOT NULL, last_login_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS invitations(id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), email TEXT NOT NULL,
 role TEXT NOT NULL CHECK(role IN ('owner','admin','operator','viewer')), token_hash TEXT NOT NULL UNIQUE, invited_by TEXT NOT NULL,
 created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL, accepted_at INTEGER NOT NULL DEFAULT 0, revoked_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS subscriptions(tenant_id TEXT PRIMARY KEY REFERENCES tenants(id), plan TEXT NOT NULL, status TEXT NOT NULL,
 stripe_customer_id TEXT NOT NULL DEFAULT '', stripe_subscription_id TEXT NOT NULL DEFAULT '', period_end INTEGER NOT NULL DEFAULT 0,
 past_due_since INTEGER NOT NULL DEFAULT 0, cancelling INTEGER NOT NULL DEFAULT 0, keep_days INTEGER NOT NULL DEFAULT 0,
 keep_until INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL, uncollected_id TEXT NOT NULL DEFAULT '', checkout_id TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS closures(tenant_id TEXT PRIMARY KEY REFERENCES tenants(id), requested_by TEXT NOT NULL,
 requested_at INTEGER NOT NULL, purge_after INTEGER NOT NULL, purging_at INTEGER NOT NULL DEFAULT 0, completed_at INTEGER NOT NULL DEFAULT 0,
 files INTEGER NOT NULL DEFAULT 0, bytes INTEGER NOT NULL DEFAULT 0, was_cancelled INTEGER NOT NULL DEFAULT 0,
 was_suspended INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS notices(tenant_id TEXT NOT NULL REFERENCES tenants(id), kind TEXT NOT NULL, period TEXT NOT NULL,
 created_at INTEGER NOT NULL, mailed_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(tenant_id,kind,period));
CREATE TABLE IF NOT EXISTS alert_mails(event_id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), status TEXT NOT NULL DEFAULT 'pending',
 attempts INTEGER NOT NULL DEFAULT 0, messages INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS alert_mails_by_tenant ON alert_mails(tenant_id,updated_at);
CREATE TABLE IF NOT EXISTS banned_accounts(subject TEXT PRIMARY KEY, email TEXT NOT NULL, reason TEXT NOT NULL, banned_at INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS audit_by_time ON audit_log(ts);
CREATE INDEX IF NOT EXISTS alert_events_by_time ON alert_events(occurred_at);
CREATE TABLE IF NOT EXISTS terms_acceptances(subject TEXT NOT NULL, version TEXT NOT NULL, terms_url TEXT NOT NULL, privacy_url TEXT NOT NULL,
 accepted_at INTEGER NOT NULL, source_ip TEXT NOT NULL, PRIMARY KEY(subject,version));
CREATE TABLE IF NOT EXISTS announcements(id TEXT PRIMARY KEY, title TEXT NOT NULL, body TEXT NOT NULL, url TEXT NOT NULL DEFAULT '',
 mail INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, ends_at INTEGER NOT NULL, withdrawn_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS announcement_mails(announcement_id TEXT NOT NULL REFERENCES announcements(id), subject TEXT NOT NULL,
 attempts INTEGER NOT NULL DEFAULT 0, sent_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(announcement_id,subject));
CREATE TABLE IF NOT EXISTS stripe_events(id TEXT PRIMARY KEY, type TEXT NOT NULL, received_at INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS invitations_by_tenant ON invitations(tenant_id,expires_at);
CREATE TABLE IF NOT EXISTS console_sessions(hash TEXT PRIMARY KEY, subject TEXT NOT NULL, role TEXT NOT NULL, tenant_id TEXT NOT NULL,
 csrf TEXT NOT NULL, issued_at INTEGER NOT NULL, used_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	for _, column := range []string{"closures ADD COLUMN was_cancelled INTEGER NOT NULL DEFAULT 0", "closures ADD COLUMN was_suspended INTEGER NOT NULL DEFAULT 0",
		"subscriptions ADD COLUMN uncollected_id TEXT NOT NULL DEFAULT ''", "subscriptions ADD COLUMN checkout_id TEXT NOT NULL DEFAULT ''",
		"subscriptions ADD COLUMN checked_at INTEGER NOT NULL DEFAULT 0", "subscriptions ADD COLUMN checkout_at INTEGER NOT NULL DEFAULT 0",
		"notices ADD COLUMN told TEXT NOT NULL DEFAULT '[]'", "closures ADD COLUMN told TEXT NOT NULL DEFAULT '[]'", "closures ADD COLUMN mail_at INTEGER NOT NULL DEFAULT 0",
		"console_sessions ADD COLUMN device TEXT NOT NULL DEFAULT ''", "console_sessions ADD COLUMN ip TEXT NOT NULL DEFAULT ''",
		"alert_rules ADD COLUMN email INTEGER NOT NULL DEFAULT 0", "alert_rules ADD COLUMN condition TEXT NOT NULL DEFAULT 'above'",
		"alert_rules ADD COLUMN service TEXT NOT NULL DEFAULT ''", "alert_rules ADD COLUMN query TEXT NOT NULL DEFAULT ''",
		"alert_rules ADD COLUMN last_error TEXT NOT NULL DEFAULT ''", "alert_rules ADD COLUMN quiet_since INTEGER NOT NULL DEFAULT 0", "alert_mails ADD COLUMN sent_to TEXT NOT NULL DEFAULT '[]'",
		"subscriptions ADD COLUMN missing_since INTEGER NOT NULL DEFAULT 0", "subscriptions ADD COLUMN unknown_price TEXT NOT NULL DEFAULT ''",
		"notices ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0",
		"notices ADD COLUMN mail_at INTEGER NOT NULL DEFAULT 0", "closures ADD COLUMN mail_attempts INTEGER NOT NULL DEFAULT 0"} {
		if _, err := db.Exec("ALTER TABLE " + column); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	if _, err := db.Exec("ALTER TABLE api_keys ADD COLUMN created_by TEXT NOT NULL DEFAULT ''"); err == nil {
		// The audit log says who made the keys that are already there.
		if _, err := db.Exec(`UPDATE api_keys SET created_by=COALESCE((SELECT l.actor FROM audit_log l WHERE l.tenant_id=api_keys.tenant_id
 AND (l.action='key_create' AND l.object=api_keys.id OR l.action='key_rotate' AND l.object=api_keys.rotated_from AND instr(l.detail,api_keys.id)>0)
 ORDER BY l.id DESC LIMIT 1),'') WHERE revoked_at=0`); err != nil {
			return err
		}
	} else if !strings.Contains(err.Error(), "duplicate column") {
		return err
	}
	if err := allowSameNames(db); err != nil {
		return err
	}
	if err := createUsageMonths(db); err != nil {
		return err
	}
	if os.IsNotExist(marked) {
		if err = persist(marker, []byte("Cairn v1\n")); err != nil {
			return err
		}
	}
	if err = s.loadFiles(); err != nil {
		return err
	}
	return s.loadRecent()
}

// Upgrade pre-catalog data once. Subsequently only committed catalog rows
// are authoritative, so an abandoned rewrite can never reappear on restart.
func (s *store) importLegacy(tx *sql.Tx) error {
	dirs, err := os.ReadDir(s.path("segments"))
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		raw, err := os.ReadFile(s.path("segments", d.Name(), "manifest.json"))
		if err != nil {
			return err
		}
		var m manifest
		if err = json.Unmarshal(raw, &m); err != nil {
			return err
		}
		for i, f := range m.Files {
			if err = validatePart(d.Name(), f); err != nil {
				return err
			}
			p, _, err := s.inspectPart(context.Background(), f.Path, nil)
			if err != nil {
				return err
			}
			m.Files[i] = p
			m.ReceivedAt = max(m.ReceivedAt, p.ReceivedAt)
		}
		if err = insertManifest(tx, d.Name(), m); err != nil {
			return err
		}
	}
	return nil
}

func validatePart(segmentID string, p part) error {
	if !filepath.IsLocal(segmentID) || filepath.Base(segmentID) != segmentID || segmentID == "." ||
		!filepath.IsLocal(p.Path) || filepath.Clean(p.Path) != p.Path ||
		!strings.HasPrefix(p.Path, "segments/"+segmentID+"/") || !strings.HasSuffix(p.Path, ".parquet") ||
		strings.ContainsAny(p.Path, "*?[]") || p.Service == "" || p.Start.After(p.End) {
		return fmt.Errorf("invalid file metadata in segment %q", segmentID)
	}
	for _, b := range p.Blobs {
		if strings.HasSuffix(b.Name, packSuffix) {
			if len(p.Blobs) != 1 || b.Name != digest(p.Path)+packSuffix || b.Bytes <= 0 || b.Bytes > maxPackedBytes || len(b.SHA256) != 64 {
				return errors.New("invalid packed sidecar")
			}
			continue
		}
		if len(b.Name) != len(".json.zst")+64 || !strings.HasSuffix(b.Name, ".json.zst") ||
			filepath.Base(b.Name) != b.Name || strings.ContainsAny(b.Name, "*?[]") {
			return errors.New("invalid sidecar name")
		}
	}
	return p.validateLayout()
}

func (s *store) loadFiles() error {
	rows, err := s.catalog.Query("SELECT segment, metadata, uploaded_at, tenant_id FROM files WHERE retired_at=0 ORDER BY rowid")
	if err != nil {
		return err
	}
	defer rows.Close()
	var files []part
	for rows.Next() {
		var id, raw string
		var uploaded int64
		var tenant string
		if err = rows.Scan(&id, &raw, &uploaded, &tenant); err != nil {
			return err
		}
		var p part
		if err = json.Unmarshal([]byte(raw), &p); err != nil {
			return err
		}
		if err = validatePart(id, p); err != nil {
			return err
		}
		p.UploadedAt = uploaded
		p.Tenant = tenant
		files = append(files, p)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows.Close()
	masks, err := s.catalog.Query(`SELECT d.path,d.hidden_ids FROM deletion_files d JOIN files f ON d.path=f.path AND d.tenant_id=f.tenant_id WHERE f.retired_at=0`)
	if err != nil {
		return err
	}
	defer masks.Close()
	hidden := map[string][]string{}
	for masks.Next() {
		var path, raw string
		if err = masks.Scan(&path, &raw); err != nil {
			return err
		}
		var ids []string
		if err = json.Unmarshal([]byte(raw), &ids); err != nil {
			return err
		}
		hidden[path] = append(hidden[path], ids...)
	}
	if err = masks.Err(); err != nil {
		return err
	}
	s.files = files
	s.hidden = hidden
	return nil
}

func insertManifest(tx *sql.Tx, id string, m manifest) error {
	if _, err := tx.Exec("INSERT INTO segments(id,tenant_id,received_at) VALUES(?,?,?)", id, tenantOrDefault(m.Tenant), m.ReceivedAt); err != nil {
		return err
	}
	return insertParts(tx, id, m)
}

func insertParts(tx *sql.Tx, id string, m manifest) error {
	for _, p := range m.Files {
		if err := validatePart(id, p); err != nil {
			return err
		}
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO files(path,tenant_id,segment,service,min_us,max_us,metadata,uploaded_at) VALUES(?,?,?,?,?,?,?,?)`,
			p.Path, tenantOrDefault(m.Tenant), id, p.Service, p.Start.UnixMicro(), p.End.UnixMicro(), string(raw), p.UploadedAt); err != nil {
			return err
		}
	}
	if len(m.Keys) > 0 {
		if err := appendRecent(tx, m.Tenant, m.Keys); err != nil {
			return err
		}
	}
	if m.Count == 0 {
		return nil
	} // Rewrites and migrations do not count as fresh traffic.
	for parserID, stat := range m.Parsers {
		if _, err := tx.Exec(`INSERT INTO parser_traffic(minute,parser_id,accepted,failed,tenant_id) VALUES(?,?,?,?,?)
 ON CONFLICT(parser_id,minute,tenant_id) DO UPDATE SET accepted=accepted+excluded.accepted,failed=failed+excluded.failed`,
			m.ReceivedAt/60000, parserID, stat.Accepted, stat.Failed, tenantOrDefault(m.Tenant)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO traffic(minute,source_id,accepted,errors,failed,raw_bytes,compressed_bytes,tenant_id)
 VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(minute,source_id,tenant_id) DO UPDATE SET
 accepted=accepted+excluded.accepted, errors=errors+excluded.errors,failed=failed+excluded.failed,
 raw_bytes=raw_bytes+excluded.raw_bytes,compressed_bytes=compressed_bytes+excluded.compressed_bytes`,
		m.ReceivedAt/60000, m.Source, m.Count, m.Errors, m.Failed, m.Raw, m.Compressed, tenantOrDefault(m.Tenant)); err != nil {
		return err
	}
	if m.Source != "" {
		_, err := tx.Exec(`UPDATE sources SET last_seen_at=?,first_log=CASE WHEN first_at=0 THEN ? ELSE first_log END,
		first_at=CASE WHEN first_at=0 THEN ? ELSE first_at END WHERE id=? AND tenant_id=?`, m.ReceivedAt, m.FirstID, m.ReceivedAt, m.Source, tenantOrDefault(m.Tenant))
		return err
	}
	return nil
}

// install atomically switches the active file set and publishes exactly the
// same change to in-process readers. Caller holds writeMu. Rewrites may have
// no replacement (deleting all records in a file).
func (s *store) install(id string, m manifest, old []part, extra ...func(*sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	retired := map[string]bool{}
	err := inTx(s.catalog, func(tx *sql.Tx) error {
		if id != "" {
			if err := insertManifest(tx, id, m); err != nil {
				return err
			}
		}
		now := time.Now().UnixMilli()
		for _, p := range old {
			r, err := tx.Exec("UPDATE files SET retired_at=?,replacement=? WHERE path=? AND tenant_id=? AND retired_at=0", now, id, p.Path, tenantOrDefault(p.Tenant))
			if err != nil {
				return err
			}
			if n, _ := r.RowsAffected(); n != 1 {
				return errors.New("stale rewrite")
			}
			retired[p.Path] = true
		}
		for _, commit := range extra {
			if err := commit(tx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(retired) > 0 {
		active := make([]part, 0, len(s.files))
		for _, p := range s.files {
			if !retired[p.Path] {
				active = append(active, p)
			} else {
				delete(s.hidden, p.Path)
			}
		}
		s.files = active
	}
	s.register(m)
	// Only an interrupted publication needs the staging manifest. After
	// commit the catalog owns the file summaries and bounded fingerprints.
	if id != "" {
		_ = os.Remove(s.path("segments", id, "manifest.json"))
	}
	s.revision++
	s.results.clear()
	return nil
}

// allowSameNames drops the rule that organisation names are unique: refusing or
// changing a taken name would tell a stranger who the customers are. SQLite can
// only do that by rebuilding the table; the other tables keep referring to it by
// name, which needs the reference check off for the moment.
func allowSameNames(db *sql.DB) error {
	var unique bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_index_list('tenants') l, pragma_index_info(l.name) i WHERE l."unique"=1 AND i.name='name')`).Scan(&unique); err != nil || !unique {
		return err
	}
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	err = func() error {
		tx, err := c.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.Exec(`CREATE TABLE tenants_rebuilt(id TEXT PRIMARY KEY, name TEXT NOT NULL, created_at INTEGER NOT NULL, status TEXT NOT NULL DEFAULT 'active');
INSERT INTO tenants_rebuilt(id,name,created_at,status) SELECT id,name,created_at,status FROM tenants;
DROP TABLE tenants;
ALTER TABLE tenants_rebuilt RENAME TO tenants;
CREATE INDEX IF NOT EXISTS tenants_by_status ON tenants(status)`); err != nil {
			return err
		}
		return tx.Commit()
	}()
	_, on := c.ExecContext(ctx, "PRAGMA foreign_keys=ON")
	return errors.Join(err, on)
}
