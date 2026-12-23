package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
}

type AuditEntry struct {
	ID        int64
	CreatedAt string
	Action    string
	Target    string
	Details   string
}


func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite state: %w", err)
	}
	db.SetMaxOpenConns(1)

	ctx := context.Background()
	for _, pragma := range []string{
		"PRAGMA foreign_keys = ON",
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA busy_timeout = 5000",
	} {
		if _, err := db.ExecContext(ctx, pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("configure sqlite state: %w", err)
		}
	}

	store := &Store{db: db}
	if err := store.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("chmod sqlite state: %w", err)
	}
	return store, nil
}

func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) migrate(ctx context.Context) error {
	const schema = `
CREATE TABLE IF NOT EXISTS apps (
	id INTEGER PRIMARY KEY,
	owner TEXT NOT NULL,
	name TEXT NOT NULL,
	type TEXT NOT NULL,
	root TEXT NOT NULL,
	port INTEGER NOT NULL DEFAULT 0,
	command TEXT NOT NULL DEFAULT '',
	service_json TEXT NOT NULL DEFAULT '{}',
	created_at TEXT NOT NULL,
	UNIQUE(owner, name)
);


-- ChatGPT access belongs to one application and one random connection ID.
-- Deleting the application removes every client, request and token even if
-- its numeric ID is subsequently reused.
CREATE TABLE IF NOT EXISTS mcp_connections (
    app_id INTEGER PRIMARY KEY REFERENCES apps(id) ON DELETE CASCADE,
    connection_id TEXT NOT NULL UNIQUE,
    resource TEXT NOT NULL UNIQUE,
    owner TEXT NOT NULL,
    root TEXT NOT NULL,
    app_created_at TEXT NOT NULL,
    enabled_at INTEGER NOT NULL,
    authorized_at INTEGER NOT NULL DEFAULT 0,
    last_success_at INTEGER NOT NULL DEFAULT 0,
    revoked_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS mcp_clients (
    client_id TEXT PRIMARY KEY,
    connection_id TEXT NOT NULL REFERENCES mcp_connections(connection_id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS mcp_requests (
    request_id TEXT PRIMARY KEY,
    poll_hash TEXT NOT NULL UNIQUE,
    client_id TEXT NOT NULL REFERENCES mcp_clients(client_id) ON DELETE CASCADE,
    challenge TEXT NOT NULL,
    oauth_state TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    decision TEXT NOT NULL DEFAULT 'pending'
        CHECK(decision IN ('pending','approved','denied'))
);
CREATE TABLE IF NOT EXISTS mcp_codes (
    code_hash TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES mcp_clients(client_id) ON DELETE CASCADE,
    challenge TEXT NOT NULL,
    expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS mcp_tokens (
    access_hash TEXT PRIMARY KEY,
    refresh_hash TEXT NOT NULL UNIQUE,
    client_id TEXT NOT NULL REFERENCES mcp_clients(client_id) ON DELETE CASCADE,
    access_expires_at INTEGER NOT NULL,
    refresh_expires_at INTEGER NOT NULL
);
-- Static API credentials are independent of OAuth clients and token rotation.
CREATE TABLE IF NOT EXISTS mcp_api_tokens (
    token_id TEXT PRIMARY KEY,
    connection_id TEXT NOT NULL REFERENCES mcp_connections(connection_id) ON DELETE CASCADE,
    token_hash TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL,
    mode TEXT NOT NULL CHECK(mode IN ('user','sudo','root')),
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL DEFAULT 0,
    last_success_at INTEGER NOT NULL DEFAULT 0,
    revoked_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_mcp_api_tokens_connection ON mcp_api_tokens(connection_id);
CREATE INDEX IF NOT EXISTS idx_mcp_clients_connection ON mcp_clients(connection_id);
CREATE INDEX IF NOT EXISTS idx_mcp_requests_client ON mcp_requests(client_id);
CREATE INDEX IF NOT EXISTS idx_mcp_codes_client ON mcp_codes(client_id);
CREATE INDEX IF NOT EXISTS idx_mcp_tokens_client ON mcp_tokens(client_id);

CREATE TABLE IF NOT EXISTS databases (
	id INTEGER PRIMARY KEY,
	engine TEXT NOT NULL,
	name TEXT NOT NULL,
	username TEXT NOT NULL,
	password TEXT NOT NULL,
	created_at TEXT NOT NULL,
	UNIQUE(engine, name)
);

CREATE TABLE IF NOT EXISTS domains (
	app_id INTEGER PRIMARY KEY,
	domain TEXT NOT NULL UNIQUE,
	port INTEGER NOT NULL,
	root TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL DEFAULT 'proxy',
	template TEXT NOT NULL DEFAULT '',
	FOREIGN KEY(app_id) REFERENCES apps(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS standalone_domains (
	id INTEGER PRIMARY KEY,
	domain TEXT NOT NULL UNIQUE,
	port INTEGER NOT NULL DEFAULT 0,
	root TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL DEFAULT 'parked',
	template TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS app_databases (
	app_id INTEGER NOT NULL,
	database_id INTEGER NOT NULL,
	env_name TEXT NOT NULL,
	created_at TEXT NOT NULL,
	PRIMARY KEY(app_id, env_name),
	FOREIGN KEY(app_id) REFERENCES apps(id) ON DELETE CASCADE,
	FOREIGN KEY(database_id) REFERENCES databases(id) ON DELETE RESTRICT
);

CREATE INDEX IF NOT EXISTS idx_app_databases_database_id
	ON app_databases(database_id);

CREATE TABLE IF NOT EXISTS deployments (
	app_id INTEGER PRIMARY KEY,
	repository TEXT NOT NULL DEFAULT '',
	branch TEXT NOT NULL DEFAULT 'main',
	current_commit TEXT NOT NULL DEFAULT '',
	previous_commit TEXT NOT NULL DEFAULT '',
	deployed_at TEXT NOT NULL DEFAULT '',
	FOREIGN KEY(app_id) REFERENCES apps(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS app_cron_jobs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	app_id INTEGER NOT NULL,
	name TEXT NOT NULL,
	schedule TEXT NOT NULL,
	command TEXT NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	FOREIGN KEY(app_id) REFERENCES apps(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_app_cron_jobs_app_id ON app_cron_jobs(app_id);

CREATE TABLE IF NOT EXISTS background_commands (
	id TEXT PRIMARY KEY,
	username TEXT NOT NULL,
	app_id INTEGER NOT NULL DEFAULT 0,
	workdir TEXT NOT NULL,
	command TEXT NOT NULL,
	created_at TEXT NOT NULL,
	stopped_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_background_commands_created_at
	ON background_commands(created_at);

CREATE TABLE IF NOT EXISTS settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS audit_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	created_at TEXT NOT NULL,
	action TEXT NOT NULL,
	target TEXT NOT NULL DEFAULT '',
	details TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_audit_log_created_at
	ON audit_log(created_at);

CREATE TABLE IF NOT EXISTS http_perf_requests (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	source_key TEXT NOT NULL UNIQUE,
	time_ns INTEGER NOT NULL,
	app_id INTEGER NOT NULL DEFAULT 0,
	domain TEXT NOT NULL,
	method TEXT NOT NULL,
	route TEXT NOT NULL,
	protocol TEXT NOT NULL DEFAULT '',
	status INTEGER NOT NULL,
	duration_ms REAL NOT NULL,
	response_bytes INTEGER NOT NULL,
	request_id TEXT NOT NULL DEFAULT '',
	server_timings TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_perf_time ON http_perf_requests(time_ns);
CREATE INDEX IF NOT EXISTS idx_perf_domain_time ON http_perf_requests(domain,time_ns);
CREATE INDEX IF NOT EXISTS idx_perf_app_time ON http_perf_requests(app_id,time_ns);

CREATE TABLE IF NOT EXISTS http_perf_rollup (
	hour_ns INTEGER NOT NULL,
	domain TEXT NOT NULL,
	app_id INTEGER NOT NULL DEFAULT 0,
	method TEXT NOT NULL,
	route TEXT NOT NULL,
	requests INTEGER NOT NULL DEFAULT 0,
	total_ms REAL NOT NULL DEFAULT 0,
	errors_5xx INTEGER NOT NULL DEFAULT 0,
	slow_500 INTEGER NOT NULL DEFAULT 0,
	max_ms REAL NOT NULL DEFAULT 0,
	PRIMARY KEY(hour_ns,domain,app_id,method,route)
);

CREATE TABLE IF NOT EXISTS http_perf_cursor (
	driver TEXT PRIMARY KEY,
	cursor TEXT NOT NULL DEFAULT '',
	scanned INTEGER NOT NULL DEFAULT 0,
	parse_errors INTEGER NOT NULL DEFAULT 0,
	dropped INTEGER NOT NULL DEFAULT 0,
	last_success_ns INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS http_perf_restarts (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	app_id INTEGER NOT NULL,
	started_ns INTEGER NOT NULL,
	service TEXT NOT NULL,
	source TEXT NOT NULL,
	reason TEXT NOT NULL DEFAULT '',
	UNIQUE(app_id,started_ns,source)
);
CREATE INDEX IF NOT EXISTS idx_perf_restarts_time ON http_perf_restarts(started_ns);

CREATE TABLE IF NOT EXISTS http_perf_lifecycle (
	app_id INTEGER NOT NULL,
	event_ns INTEGER NOT NULL,
	kind TEXT NOT NULL,
	service TEXT NOT NULL,
	source TEXT NOT NULL,
	reason TEXT NOT NULL DEFAULT '',
	PRIMARY KEY(app_id,event_ns,kind,source)
);
CREATE INDEX IF NOT EXISTS idx_perf_lifecycle_time ON http_perf_lifecycle(event_ns);


`
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("migrate sqlite state: %w", err)
	}
	for _, statement := range []string{
		"ALTER TABLE domains ADD COLUMN root TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE domains ADD COLUMN kind TEXT NOT NULL DEFAULT 'proxy'",
		"ALTER TABLE deployments ADD COLUMN auto_deploy INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE deployments ADD COLUMN auto_deploy_interval_sec INTEGER NOT NULL DEFAULT 300",
		"ALTER TABLE deployments ADD COLUMN last_checked_at TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE http_perf_cursor ADD COLUMN backlog INTEGER NOT NULL DEFAULT 0",
	} {
		if _, err := s.db.ExecContext(ctx, statement); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return fmt.Errorf("migrate sqlite state: %w", err)
		}
	}
	return nil
}

func (s *Store) Setting(key string) (string, bool, error) {
	var value string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec(`
		INSERT INTO settings(key, value) VALUES(?, ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value
	`, key, value)
	return err
}

func (s *Store) Audit(ctx context.Context, action, target, details string) {
	if s == nil || s.db == nil {
		return
	}
	_, _ = s.db.ExecContext(
		ctx,
		`INSERT INTO audit_log(created_at, action, target, details)
		 VALUES(strftime('%Y-%m-%dT%H:%M:%fZ','now'), ?, ?, ?)`,
		action, target, details,
	)
	// Audit retention is applied on writes, so the cap remains effective without
	// a background worker or a new service. Invalid settings are ignored.
	days := 30
	var configured int
	if err := s.db.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM settings WHERE key = 'logs.audit_retention_days'`).Scan(&configured); err == nil && configured >= 1 && configured <= 365 {
		days = configured
	}
	{
		_, _ = s.db.ExecContext(ctx, `DELETE FROM audit_log
			WHERE created_at < strftime('%Y-%m-%dT%H:%M:%fZ', 'now', ?)`,
			fmt.Sprintf("-%d days", days))
	}
}

func (s *Store) RecentAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	if limit < 1 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, created_at, action, target, details
		FROM audit_log
		ORDER BY id DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []AuditEntry
	for rows.Next() {
		var entry AuditEntry
		if err := rows.Scan(&entry.ID, &entry.CreatedAt, &entry.Action, &entry.Target, &entry.Details); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}
