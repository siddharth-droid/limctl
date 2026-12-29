package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

type migration struct {
	version int
	sql     string
}

var migrations = []migration{
	{
		version: 1,
		sql: `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	applied_at_utc TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
	session_id TEXT PRIMARY KEY,
	provider TEXT NOT NULL,
	provider_version TEXT,
	account_profile_id TEXT,
	provider_session_id TEXT,
	management_state TEXT NOT NULL,
	state TEXT NOT NULL,
	process_exit_code INTEGER,
	task_outcome TEXT NOT NULL,
	control_requested_action TEXT,
	control_confirmed_outcome TEXT,
	repo_id TEXT,
	worktree_path TEXT NOT NULL,
	branch TEXT,
	model TEXT,
	pid INTEGER,
	pgid INTEGER,
	process_started_at_utc TEXT,
	runtime_driver_id TEXT NOT NULL,
	reported_sandbox_json TEXT,
	verified_enforcement_json TEXT,
	created_at_utc TEXT NOT NULL,
	updated_at_utc TEXT NOT NULL,
	ended_at_utc TEXT
);
CREATE INDEX IF NOT EXISTS idx_sessions_state ON sessions(state);
CREATE INDEX IF NOT EXISTS idx_sessions_provider_sid ON sessions(provider, provider_session_id);
CREATE INDEX IF NOT EXISTS idx_sessions_profile ON sessions(provider, account_profile_id);

CREATE TABLE IF NOT EXISTS turns (
	turn_id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
	provider_turn_id TEXT,
	turn_index INTEGER NOT NULL,
	state TEXT NOT NULL,
	turn_outcome TEXT NOT NULL,
	prompt_summary TEXT,
	stop_reason TEXT,
	duration_ms INTEGER,
	started_at_utc TEXT NOT NULL,
	completed_at_utc TEXT
);
CREATE INDEX IF NOT EXISTS idx_turns_session ON turns(session_id, turn_index);
CREATE UNIQUE INDEX IF NOT EXISTS idx_turns_provider_tid ON turns(session_id, provider_turn_id) WHERE provider_turn_id IS NOT NULL AND provider_turn_id != '';

CREATE TABLE IF NOT EXISTS tool_executions (
	tool_id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
	turn_id TEXT REFERENCES turns(turn_id) ON DELETE SET NULL,
	provider_tool_call_id TEXT NOT NULL,
	tool_name TEXT NOT NULL,
	category TEXT NOT NULL,
	command_or_target_summary TEXT,
	command_fingerprint TEXT,
	status TEXT NOT NULL,
	exit_code INTEGER,
	duration_ms INTEGER,
	workspace_hash_before TEXT,
	workspace_hash_after TEXT,
	channels_seen_json TEXT NOT NULL,
	started_at_utc TEXT NOT NULL,
	completed_at_utc TEXT,
	UNIQUE(session_id, provider_tool_call_id)
);
CREATE INDEX IF NOT EXISTS idx_tools_session_fp ON tool_executions(session_id, command_fingerprint);

CREATE TABLE IF NOT EXISTS events (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	event_id TEXT NOT NULL UNIQUE,
	dedup_key TEXT NOT NULL UNIQUE,
	schema_version TEXT NOT NULL,
	occurred_at_utc TEXT NOT NULL,
	ingested_at_utc TEXT NOT NULL,
	session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
	turn_id TEXT,
	tool_id TEXT,
	provider TEXT NOT NULL,
	account_profile_id TEXT,
	channel TEXT NOT NULL,
	provenance TEXT NOT NULL,
	event_type TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	provider_meta_json TEXT
);
CREATE INDEX IF NOT EXISTS idx_events_session_seq ON events(session_id, seq);
CREATE INDEX IF NOT EXISTS idx_events_type_time ON events(event_type, occurred_at_utc);

CREATE TABLE IF NOT EXISTS usage_snapshots (
	snapshot_id TEXT PRIMARY KEY,
	dedup_key TEXT NOT NULL UNIQUE,
	session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
	turn_id TEXT,
	provider TEXT NOT NULL,
	account_profile_id TEXT,
	model TEXT,
	usage_scope TEXT NOT NULL,
	accounting_mode TEXT NOT NULL,
	provider_message_id TEXT,
	step_total_tokens INTEGER,
	step_input_tokens INTEGER,
	step_cached_input_tokens INTEGER,
	step_cache_write_tokens INTEGER,
	step_output_tokens INTEGER,
	step_reasoning_tokens INTEGER,
	cum_total_tokens INTEGER,
	cum_input_tokens INTEGER,
	cum_cached_input_tokens INTEGER,
	cum_cache_write_tokens INTEGER,
	cum_output_tokens INTEGER,
	cum_reasoning_tokens INTEGER,
	context_window_tokens INTEGER,
	cost_usd REAL,
	cost_basis TEXT NOT NULL,
	billing_status TEXT NOT NULL,
	observed_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_usage_session_scope ON usage_snapshots(session_id, usage_scope, observed_at_utc);

CREATE TABLE IF NOT EXISTS quota_snapshots (
	quota_id TEXT PRIMARY KEY,
	dedup_key TEXT NOT NULL UNIQUE,
	provider TEXT NOT NULL,
	account_profile_id TEXT NOT NULL,
	rate_limit_bucket TEXT NOT NULL,
	plan_type TEXT,
	window_id TEXT NOT NULL,
	duration_seconds INTEGER,
	utilization_pct REAL,
	resets_at_utc TEXT,
	status TEXT,
	overage_enabled INTEGER,
	is_using_overage INTEGER,
	source TEXT NOT NULL,
	observed_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_quota_lookup ON quota_snapshots(provider, account_profile_id, rate_limit_bucket, window_id, observed_at_utc DESC);
`,
	},
	{
		version: 2,
		sql: `
ALTER TABLE sessions ADD COLUMN process_start_ticks INTEGER;
ALTER TABLE sessions ADD COLUMN process_boot_id TEXT;
`,
	},
	{
		version: 3,
		sql: `
ALTER TABLE tool_executions ADD COLUMN status_provenance TEXT NOT NULL DEFAULT 'observed';
ALTER TABLE tool_executions ADD COLUMN status_reason TEXT;
ALTER TABLE tool_executions ADD COLUMN side_effects TEXT;
CREATE INDEX IF NOT EXISTS idx_tools_session_status ON tool_executions(session_id, status);
CREATE INDEX IF NOT EXISTS idx_events_turn ON events(session_id, turn_id);
`,
	},
	{
		version: 4,
		sql: `
ALTER TABLE sessions ADD COLUMN title TEXT;
ALTER TABLE sessions ADD COLUMN access_mode TEXT;
ALTER TABLE sessions ADD COLUMN requested_runtime TEXT;
ALTER TABLE sessions ADD COLUMN run_seq INTEGER NOT NULL DEFAULT 1;
CREATE TABLE attention_dismissals (
	item_id TEXT PRIMARY KEY,
	dismissed_at_utc TEXT NOT NULL
);
`,
	},
	{
		version: 5,
		sql:     `ALTER TABLE sessions ADD COLUMN baseline_json TEXT;`,
	},
	{
		// Until now the recorded time of an isolated command included the wait for its approval. The two cannot
		// be told apart afterwards, so old values move to a column of their own.
		version: 6,
		sql: `
ALTER TABLE tool_executions ADD COLUMN approval_wait_ms INTEGER;
ALTER TABLE tool_executions ADD COLUMN combined_ms INTEGER;
UPDATE tool_executions SET combined_ms = duration_ms, duration_ms = NULL WHERE tool_name = 'mcp__agctl__run';
`,
	},
}

func applyMigrations(ctx context.Context, db *sql.DB) error {
	return migrateTo(ctx, db, len(migrations))
}

// OpenAt creates a database as an earlier version of limctl left it. Only tests need that.
func OpenAt(ctx context.Context, path string, version int) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	return db, migrateTo(ctx, db, version)
}

func migrateTo(ctx context.Context, db *sql.DB, last int) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at_utc TEXT NOT NULL);`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	for _, m := range migrations[:last] {
		var exists int
		err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, m.version).Scan(&exists)
		if err != nil {
			return fmt.Errorf("check migration v%d: %w", m.version, err)
		}
		if exists > 0 {
			continue
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration v%d: %w", m.version, err)
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration v%d: %w", m.version, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at_utc) VALUES(?, ?)`, m.version, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration v%d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration v%d: %w", m.version, err)
		}
	}
	return nil
}
