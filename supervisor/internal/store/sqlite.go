package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/schema"
)

// SQLiteStore enforces single-writer discipline and transactional event + materialized-state persistence.
type SQLiteStore struct {
	db *sql.DB
	mu sync.Mutex

	// Optional test-only hook invoked inside the ingest transaction before commit to verify rollback atomicity.
	beforeCommitHook func(ctx context.Context, tx *sql.Tx, ev schema.NormalizedEvent) error

	// observer is told about each newly committed event, after the store lock is released.
	observer func(schema.NormalizedEvent)
}

// SetObserver registers a callback for newly committed events. Call it before ingestion starts. It
// runs on the ingesting goroutine, so it must return quickly.
func (s *SQLiteStore) SetObserver(f func(schema.NormalizedEvent)) { s.observer = f }

// IngestResult distinguishes fresh inserts, idempotent duplicates, and rejected out-of-order state transitions.
type IngestResult struct {
	Duplicate           bool
	StateTransitionErr  error
	MaterializedUpdated bool
}

// SessionRecord mirrors the sessions table for inspection and verification.
type SessionRecord struct {
	SessionID               string
	Provider                string
	ProviderVersion         string
	AccountProfileID        string
	ProviderSessionID       string
	ManagementState         schema.ManagementState
	State                   schema.SessionState
	ProcessExitCode         *int
	TaskOutcome             schema.TaskOutcome
	ControlRequestedAction  *string
	ControlConfirmedOutcome *string
	RepoID                  string
	WorktreePath            string
	Branch                  string
	Model                   string
	PID                     *int
	PGID                    *int
	ProcessStartTicks       *int64
	ProcessBootID           *string
	RuntimeDriverID         string
	ReportedSandboxJSON     *string
	VerifiedEnforcementJSON *string
	Title                   string // short redacted label, never the full prompt
	AccessMode              string // what the user asked for: read_only | workspace_write
	RequestedRuntime        string
	RunSeq                  int // 1 for the first process, +1 for each explicit resume
	CreatedAtUTC            string
	UpdatedAtUTC            string
	EndedAtUTC              string
	ProcessStartedAtUTC     string
}

// UsageSummary presents aggregated usage without double-counting message rows with terminal summaries
// or summing cumulative snapshots.
type UsageSummary struct {
	SessionID           string
	Provider            string
	Model               string
	AuthoritativeScope  schema.UsageScope
	InputTokens         *int64
	CachedInputTokens   *int64
	CacheWriteTokens    *int64
	OutputTokens        *int64
	ReasoningTokens     *int64
	TotalTokens         *int64
	ContextWindowTokens *int64
	CostUSD             *float64
	CostBasis           schema.CostBasis
	BillingStatus       schema.BillingStatus
	SnapshotCount       int
	ObservedAtUTC       string
}

// QuotaRecord represents the latest observed window snapshot for a provider/profile/bucket/window.
type QuotaRecord struct {
	Provider         string
	AccountProfileID string
	RateLimitBucket  string
	PlanType         *string
	WindowID         string
	DurationSeconds  *int64
	UtilizationPct   *float64
	ResetsAtUTC      *string
	Status           *string
	OverageEnabled   *bool
	IsUsingOverage   *bool
	Source           string
	ObservedAtUTC    string
}

// Open initializes a single-writer WAL SQLite database and applies versioned migrations.
func Open(ctx context.Context, dbPath string) (*SQLiteStore, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single-writer discipline: serialize all writes through one connection.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	}
	for _, p := range pragmas {
		if _, err := db.ExecContext(ctx, p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}
	if err := applyMigrations(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &SQLiteStore{db: db}, nil
}

func (s *SQLiteStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *SQLiteStore) SchemaVersion(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var v int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v)
	return v, err
}

// UpsertSession creates or initializes a session row inside a transaction.
func (s *SQLiteStore) CreateSession(ctx context.Context, rec SessionRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !rec.State.IsValid() {
		return fmt.Errorf("invalid initial session state %q", rec.State)
	}
	if rec.TaskOutcome == "" {
		rec.TaskOutcome = schema.TaskOutcomePending
	}
	if rec.ManagementState == "" {
		rec.ManagementState = schema.ManagementManaged
	}
	if rec.RuntimeDriverID == "" {
		rec.RuntimeDriverID = "native-agent-sandbox"
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
		INSERT INTO sessions (
			session_id, provider, provider_version, account_profile_id, provider_session_id,
			management_state, state, process_exit_code, task_outcome,
			control_requested_action, control_confirmed_outcome,
			repo_id, worktree_path, branch, model, runtime_driver_id,
			reported_sandbox_json, verified_enforcement_json,
			created_at_utc, updated_at_utc, title, access_mode, requested_runtime
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id) DO NOTHING
	`,
		rec.SessionID, rec.Provider, nullStr(rec.ProviderVersion), nullStr(rec.AccountProfileID), nullStr(rec.ProviderSessionID),
		string(rec.ManagementState), string(rec.State), rec.ProcessExitCode, string(rec.TaskOutcome),
		rec.ControlRequestedAction, rec.ControlConfirmedOutcome,
		nullStr(rec.RepoID), redact.String(rec.WorktreePath), nullStr(rec.Branch), nullStr(rec.Model), rec.RuntimeDriverID,
		redactOptStr(rec.ReportedSandboxJSON), redactOptStr(rec.VerifiedEnforcementJSON),
		now, now, nullStr(redact.TruncateSummary(rec.Title, 120)), nullStr(rec.AccessMode), nullStr(rec.RequestedRuntime),
	)
	if err != nil {
		return fmt.Errorf("insert session: %w", err)
	}
	return tx.Commit()
}

// IngestEvent atomically redacts and persists one normalized event alongside all materialized table updates.
func (s *SQLiteStore) IngestEvent(ctx context.Context, ev schema.NormalizedEvent) (IngestResult, error) {
	res, err := s.ingest(ctx, ev)
	if err == nil && !res.Duplicate && s.observer != nil {
		s.observer(ev)
	}
	return res, err
}

func (s *SQLiteStore) ingest(ctx context.Context, ev schema.NormalizedEvent) (IngestResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if ev.SupervisorSessionID == "" {
		return IngestResult{}, errors.New("missing supervisor_session_id")
	}
	if ev.DedupKey == "" {
		return IngestResult{}, errors.New("missing dedup_key")
	}
	if ev.SchemaVersion == "" {
		ev.SchemaVersion = schema.SchemaVersionV1
	}
	if ev.OccurredAtUTC.IsZero() {
		ev.OccurredAtUTC = time.Now().UTC()
	}
	ev.IngestedAtUTC = time.Now().UTC()
	if ev.EventID == "" {
		ev.EventID = deterministicID("evt", ev.DedupKey)
	}

	// Derive supervisor IDs from provider IDs so events and tools stay attributable to their turn.
	if ev.SupervisorTurnID == "" && ev.ProviderTurnID != "" {
		ev.SupervisorTurnID = deterministicID("turn", ev.SupervisorSessionID+":"+ev.ProviderTurnID)
	}
	if ev.SupervisorToolID == "" && ev.ProviderToolCallID != "" {
		ev.SupervisorToolID = deterministicID("tool", ev.SupervisorSessionID+":"+ev.ProviderToolCallID)
	}

	// Pre-persistence redaction on all allowlisted payloads and metadata.
	redactedPayload := redact.Map(ev.Payload)
	if redactedPayload == nil {
		redactedPayload = map[string]any{}
	}
	redactedMeta := redact.Map(ev.ProviderMeta)
	ev.Redacted = true

	payloadBytes, err := json.Marshal(redactedPayload)
	if err != nil {
		return IngestResult{}, fmt.Errorf("marshal payload: %w", err)
	}
	var metaStr sql.NullString
	if len(redactedMeta) > 0 {
		mb, err := json.Marshal(redactedMeta)
		if err != nil {
			return IngestResult{}, fmt.Errorf("marshal provider_meta: %w", err)
		}
		metaStr = sql.NullString{String: string(mb), Valid: true}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return IngestResult{}, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Insert into append-only events table, handling ONLY dedup_key uniqueness conflicts explicitly.
	_, err = tx.ExecContext(ctx, `
		INSERT INTO events (
			event_id, dedup_key, schema_version, occurred_at_utc, ingested_at_utc,
			session_id, turn_id, tool_id, provider, account_profile_id,
			channel, provenance, event_type, payload_json, provider_meta_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		ev.EventID, ev.DedupKey, ev.SchemaVersion,
		ev.OccurredAtUTC.UTC().Format(time.RFC3339Nano),
		ev.IngestedAtUTC.UTC().Format(time.RFC3339Nano),
		ev.SupervisorSessionID, nullStr(ev.SupervisorTurnID), nullStr(ev.SupervisorToolID),
		ev.Provider, nullStr(ev.AccountProfileID),
		string(ev.Channel), string(ev.Provenance), string(ev.EventType),
		string(payloadBytes), metaStr,
	)
	if err != nil {
		if isUniqueDedupConflict(err, "events.dedup_key") {
			return IngestResult{Duplicate: true}, nil
		}
		return IngestResult{}, fmt.Errorf("insert event: %w", err)
	}

	res := IngestResult{MaterializedUpdated: true}
	if transErr, err := s.materializeTx(ctx, tx, ev, redactedPayload); err != nil {
		return IngestResult{}, err
	} else if transErr != nil {
		res.StateTransitionErr = transErr
		res.MaterializedUpdated = false
	}

	if s.beforeCommitHook != nil {
		if err := s.beforeCommitHook(ctx, tx, ev); err != nil {
			return IngestResult{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return IngestResult{}, fmt.Errorf("commit tx: %w", err)
	}
	return res, nil
}

func (s *SQLiteStore) materializeTx(ctx context.Context, tx *sql.Tx, ev schema.NormalizedEvent, payload map[string]any) (transitionErr error, fatalErr error) {
	now := ev.OccurredAtUTC.UTC().Format(time.RFC3339Nano)

	// Keep provider_session_id, model, account_profile_id fresh on sessions if newly learned.
	if ev.ProviderSessionID != "" || ev.AccountProfileID != "" || ev.ProviderVersion != "" {
		_, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET provider_session_id = COALESCE(NULLIF(?, ''), provider_session_id),
			    account_profile_id  = COALESCE(NULLIF(?, ''), account_profile_id),
			    provider_version    = COALESCE(NULLIF(?, ''), provider_version),
			    updated_at_utc      = ?
			WHERE session_id = ?
		`, ev.ProviderSessionID, ev.AccountProfileID, ev.ProviderVersion, now, ev.SupervisorSessionID)
		if err != nil {
			return nil, fmt.Errorf("update session metadata: %w", err)
		}
	}

	switch ev.EventType {
	case schema.EventSessionResumed:
		return materializeResumeTx(ctx, tx, ev, now)

	case schema.EventSessionStateChanged, schema.EventSessionEnded, schema.EventSessionRecovered:
		return s.materializeSessionStateTx(ctx, tx, ev, payload, now)

	case schema.EventTurnStarted, schema.EventTurnCompleted, schema.EventTurnInterrupted, schema.EventTurnFailed:
		return s.materializeTurnTx(ctx, tx, ev, payload, now)

	case schema.EventToolRequested, schema.EventToolStarted, schema.EventToolProgress, schema.EventToolCompleted:
		return nil, s.materializeToolTx(ctx, tx, ev, now)

	case schema.EventUsageUpdated:
		return nil, s.materializeUsageTx(ctx, tx, ev, now)

	case schema.EventQuotaUpdated:
		return nil, s.materializeQuotaTx(ctx, tx, ev, now)

	case schema.EventControlRequested, schema.EventInterruptRequested:
		action, _ := payload["action"].(string)
		if action == "" {
			action = string(ev.EventType)
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE sessions SET control_requested_action = ?, control_confirmed_outcome = NULL, updated_at_utc = ? WHERE session_id = ?
		`, redact.String(action), now, ev.SupervisorSessionID)
		return nil, err

	case schema.EventControlConfirmed, schema.EventInterruptCompleted:
		outcome, _ := payload["outcome"].(string)
		if outcome == "" {
			outcome = string(ev.EventType)
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE sessions SET control_confirmed_outcome = ?, updated_at_utc = ? WHERE session_id = ?
		`, redact.String(outcome), now, ev.SupervisorSessionID)
		return nil, err
	}
	return nil, nil
}

func (s *SQLiteStore) materializeSessionStateTx(ctx context.Context, tx *sql.Tx, ev schema.NormalizedEvent, payload map[string]any, now string) (error, error) {
	var currentRaw string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM sessions WHERE session_id = ?`, ev.SupervisorSessionID).Scan(&currentRaw); err != nil {
		return nil, fmt.Errorf("load session state: %w", err)
	}
	current := schema.SessionState(currentRaw)

	toStateRaw, _ := payload["to_state"].(string)
	if toStateRaw == "" && ev.EventType == schema.EventSessionEnded {
		toStateRaw = string(schema.SessionCompleted)
	}
	target := schema.SessionState(toStateRaw)
	if target != "" {
		if err := schema.ValidateSessionTransition(current, target); err != nil {
			// Do not silently regress terminal or invalid state; preserve event audit trail and return transition error.
			return err, nil
		}
	} else {
		target = current
	}

	model, _ := payload["model"].(string)
	taskOutcome, _ := payload["task_outcome"].(string)
	var exitCode *int
	if ec, ok := asInt(payload["process_exit_code"]); ok {
		exitCode = &ec
	}
	var reportedSandbox *string
	if sb, ok := payload["reported_sandbox"]; ok && sb != nil {
		if b, err := json.Marshal(redact.Value(sb)); err == nil {
			str := string(b)
			reportedSandbox = &str
		}
	}
	var endedAt any
	if target.IsTerminal() {
		endedAt = now
	}

	_, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET state = ?,
		    model = COALESCE(NULLIF(?, ''), model),
		    task_outcome = COALESCE(NULLIF(?, ''), task_outcome),
		    process_exit_code = COALESCE(?, process_exit_code),
		    reported_sandbox_json = COALESCE(?, reported_sandbox_json),
		    ended_at_utc = COALESCE(?, ended_at_utc),
		    updated_at_utc = ?
		WHERE session_id = ?
	`, string(target), model, taskOutcome, exitCode, reportedSandbox, endedAt, now, ev.SupervisorSessionID)
	if err != nil {
		return nil, err
	}
	if target.IsTerminal() || target == schema.SessionUnknown {
		// A turn that never reported an end keeps its last observed state; only the outcome is inferred.
		if _, err := tx.ExecContext(ctx, `
			UPDATE turns SET turn_outcome = 'uncertain'
			WHERE session_id = ? AND state IN ('pending', 'running', 'awaiting_approval')
		`, ev.SupervisorSessionID); err != nil {
			return nil, err
		}
		return nil, reconcileInFlightToolsTx(ctx, tx, ev, "", schema.ToolStatusUnknown, "session_"+string(target))
	}
	return nil, nil
}

func (s *SQLiteStore) materializeTurnTx(ctx context.Context, tx *sql.Tx, ev schema.NormalizedEvent, payload map[string]any, now string) (error, error) {
	turnID := ev.SupervisorTurnID
	if turnID == "" {
		return nil, nil
	}

	var targetState schema.TurnState
	var targetOutcome schema.TurnOutcome
	switch ev.EventType {
	case schema.EventTurnStarted:
		targetState = schema.TurnRunning
		targetOutcome = schema.TurnOutcomePending
	case schema.EventTurnCompleted:
		targetState = schema.TurnCompleted
		targetOutcome = schema.TurnOutcomeCompleted
	case schema.EventTurnInterrupted:
		targetState = schema.TurnInterrupted
		targetOutcome = schema.TurnOutcomeInterrupted
	case schema.EventTurnFailed:
		targetState = schema.TurnFailed
		targetOutcome = schema.TurnOutcomeFailed
	}
	if rawOut, ok := payload["turn_outcome"].(string); ok && rawOut != "" {
		targetOutcome = schema.TurnOutcome(rawOut)
	}
	stopReason, _ := payload["stop_reason"].(string)
	var durationMS *int64
	if d, ok := asInt64(payload["duration_ms"]); ok {
		durationMS = &d
	}
	var completedAt any
	if targetState.IsTerminal() || targetState == schema.TurnInterrupted {
		completedAt = now
	}

	var currentRaw string
	err := tx.QueryRowContext(ctx, `SELECT state FROM turns WHERE turn_id = ?`, turnID).Scan(&currentRaw)
	if errors.Is(err, sql.ErrNoRows) {
		var nextIdx int
		_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(turn_index), 0) + 1 FROM turns WHERE session_id = ?`, ev.SupervisorSessionID).Scan(&nextIdx)
		_, insErr := tx.ExecContext(ctx, `
			INSERT INTO turns (
				turn_id, session_id, provider_turn_id, turn_index, state, turn_outcome,
				stop_reason, duration_ms, started_at_utc, completed_at_utc
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, turnID, ev.SupervisorSessionID, nullStr(ev.ProviderTurnID), nextIdx, string(targetState), string(targetOutcome),
			nullStr(stopReason), durationMS, now, completedAt)
		if insErr != nil {
			return nil, insErr
		}
		if targetState == schema.TurnRunning {
			return nil, resumeIdleSessionTx(ctx, tx, ev, turnID)
		}
		return nil, reconcileToolsAfterTurnTx(ctx, tx, ev, turnID, targetState)
	}
	if err != nil {
		return nil, err
	}

	if err := schema.ValidateTurnTransition(schema.TurnState(currentRaw), targetState); err != nil {
		return err, nil
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE turns
		SET state = ?,
		    turn_outcome = ?,
		    stop_reason = COALESCE(NULLIF(?, ''), stop_reason),
		    duration_ms = COALESCE(?, duration_ms),
		    completed_at_utc = COALESCE(?, completed_at_utc)
		WHERE turn_id = ?
	`, string(targetState), string(targetOutcome), stopReason, durationMS, completedAt, turnID)
	if err != nil {
		return nil, err
	}
	return nil, reconcileToolsAfterTurnTx(ctx, tx, ev, turnID, targetState)
}

func (s *SQLiteStore) materializeToolTx(ctx context.Context, tx *sql.Tx, ev schema.NormalizedEvent, now string) error {
	if ev.Tool == nil || ev.ProviderToolCallID == "" {
		return nil
	}
	t := ev.Tool
	toolID := ev.SupervisorToolID
	channelTag := string(ev.Channel)
	if hookName, ok := ev.ProviderMeta["hook_event_name"].(string); ok && hookName != "" {
		channelTag = channelTag + ":" + hookName
	}

	inferred := ev.Provenance == schema.ProvenanceInferred
	exitCode, durationMS := t.ExitCode, t.DurationMS
	if inferred {
		exitCode, durationMS = nil, nil // Only the provider can report these.
	}
	var sideEffects any
	if t.Status == schema.ToolStatusCancelled || t.Status == schema.ToolStatusUnknown {
		sideEffects = schema.SideEffectsUncertain
	}

	var existingStatusRaw, existingProvenance, channelsJSON string
	err := tx.QueryRowContext(ctx, `
		SELECT status, status_provenance, channels_seen_json FROM tool_executions
		WHERE session_id = ? AND provider_tool_call_id = ?
	`, ev.SupervisorSessionID, ev.ProviderToolCallID).Scan(&existingStatusRaw, &existingProvenance, &channelsJSON)

	if errors.Is(err, sql.ErrNoRows) {
		chBytes, _ := json.Marshal([]string{channelTag})
		var completedAt any
		if t.Status.IsSettled() && !inferred {
			completedAt = now
		}
		_, insErr := tx.ExecContext(ctx, `
			INSERT INTO tool_executions (
				tool_id, session_id, turn_id, provider_tool_call_id, tool_name, category,
				command_or_target_summary, command_fingerprint, status, exit_code, duration_ms, approval_wait_ms,
				workspace_hash_before, workspace_hash_after, channels_seen_json,
				started_at_utc, completed_at_utc, status_provenance, side_effects
			) VALUES (?, ?, (SELECT turn_id FROM turns WHERE turn_id = ?), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			toolID, ev.SupervisorSessionID, ev.SupervisorTurnID, ev.ProviderToolCallID,
			redact.String(t.ToolName), t.Category,
			redact.TruncateSummary(t.Summary, 240), nullStr(t.Fingerprint),
			string(t.Status), exitCode, durationMS, t.ApprovalWaitMS,
			t.WorkspaceBefore, t.WorkspaceAfter, string(chBytes),
			now, completedAt, string(ev.Provenance), sideEffects,
		)
		if insErr != nil || t.Status.IsSettled() {
			return insErr
		}
		return reconcileLateToolTx(ctx, tx, ev)
	}
	if err != nil {
		return err
	}

	// Merge channels_seen_json without duplicates.
	var channels []string
	_ = json.Unmarshal([]byte(channelsJSON), &channels)
	found := false
	for _, c := range channels {
		if c == channelTag {
			found = true
			break
		}
	}
	if !found {
		channels = append(channels, channelTag)
	}
	mergedCh, _ := json.Marshal(channels)

	// Monotonic guard. Late events never regress a settled tool, and an inference never replaces
	// anything the provider reported. An observed result does replace an earlier inference.
	existing := schema.ToolStatus(existingStatusRaw)
	keep := false
	switch {
	case !existing.IsSettled():
		keep = existing == schema.ToolStatusRunning && t.Status == schema.ToolStatusRequested
	case !t.Status.IsSettled() || inferred:
		keep = true
	case existing == schema.ToolStatusDenied && t.Status == schema.ToolStatusFailed:
		keep = true // Claude reports a refused tool as a failed one
	case t.Status == schema.ToolStatusUnknown:
		keep = existingProvenance != string(schema.ProvenanceInferred)
	}
	var newStatus, completedAt any
	if !keep {
		newStatus = string(t.Status)
		if t.Status.IsSettled() && !inferred {
			completedAt = now
		}
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE tool_executions
		SET status_provenance = CASE WHEN ?1 IS NULL THEN status_provenance ELSE ?2 END,
		    status_reason = CASE WHEN ?1 IS NULL THEN status_reason ELSE NULL END,
		    side_effects = CASE WHEN ?1 IS NULL THEN side_effects ELSE ?3 END,
		    status = COALESCE(?1, status),
		    turn_id = COALESCE(turn_id, (SELECT turn_id FROM turns WHERE turn_id = ?4)),
		    exit_code = COALESCE(?, exit_code),
		    duration_ms = COALESCE(?, duration_ms),
		    approval_wait_ms = COALESCE(?, approval_wait_ms),
		    command_or_target_summary = COALESCE(NULLIF(?, ''), command_or_target_summary),
		    command_fingerprint = COALESCE(NULLIF(?, ''), command_fingerprint),
		    workspace_hash_after = COALESCE(?, workspace_hash_after),
		    channels_seen_json = ?,
		    completed_at_utc = COALESCE(?, completed_at_utc)
		WHERE session_id = ? AND provider_tool_call_id = ?
	`,
		newStatus, string(ev.Provenance), sideEffects, ev.SupervisorTurnID, exitCode, durationMS, t.ApprovalWaitMS,
		redact.TruncateSummary(t.Summary, 240), t.Fingerprint,
		t.WorkspaceAfter, string(mergedCh), completedAt,
		ev.SupervisorSessionID, ev.ProviderToolCallID,
	)
	return err
}

func (s *SQLiteStore) materializeUsageTx(ctx context.Context, tx *sql.Tx, ev schema.NormalizedEvent, now string) error {
	if ev.Usage == nil {
		return nil
	}
	u := ev.Usage
	dedup := u.DedupKey
	if dedup == "" {
		dedup = ev.DedupKey
	}
	snapID := deterministicID("usg", dedup)

	var stTot, stIn, stCacheIn, stCacheW, stOut, stReas *int64
	if u.StepTokens != nil {
		stTot = u.StepTokens.Total
		stIn = u.StepTokens.Input
		stCacheIn = u.StepTokens.CachedInput
		stCacheW = u.StepTokens.CacheWrite
		stOut = u.StepTokens.Output
		stReas = u.StepTokens.Reasoning
	}
	var cTot, cIn, cCacheIn, cCacheW, cOut, cReas *int64
	if u.CumulativeTokens != nil {
		cTot = u.CumulativeTokens.Total
		cIn = u.CumulativeTokens.Input
		cCacheIn = u.CumulativeTokens.CachedInput
		cCacheW = u.CumulativeTokens.CacheWrite
		cOut = u.CumulativeTokens.Output
		cReas = u.CumulativeTokens.Reasoning
	}

	_, err := tx.ExecContext(ctx, `
		INSERT INTO usage_snapshots (
			snapshot_id, dedup_key, session_id, turn_id, provider, account_profile_id,
			model, usage_scope, accounting_mode, provider_message_id,
			step_total_tokens, step_input_tokens, step_cached_input_tokens, step_cache_write_tokens, step_output_tokens, step_reasoning_tokens,
			cum_total_tokens, cum_input_tokens, cum_cached_input_tokens, cum_cache_write_tokens, cum_output_tokens, cum_reasoning_tokens,
			context_window_tokens, cost_usd, cost_basis, billing_status, observed_at_utc
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		snapID, dedup, ev.SupervisorSessionID, nullStr(ev.SupervisorTurnID), ev.Provider, nullStr(ev.AccountProfileID),
		nullStr(u.Model), string(u.UsageScope), string(u.AccountingMode), nullStr(u.ProviderMessageID),
		stTot, stIn, stCacheIn, stCacheW, stOut, stReas,
		cTot, cIn, cCacheIn, cCacheW, cOut, cReas,
		u.ContextWindowTokens, u.CostUSD, string(u.CostBasis), string(u.BillingStatus), now,
	)
	if err != nil {
		if isUniqueDedupConflict(err, "usage_snapshots.dedup_key") {
			return nil
		}
		return fmt.Errorf("insert usage_snapshot: %w", err)
	}
	return nil
}

func (s *SQLiteStore) materializeQuotaTx(ctx context.Context, tx *sql.Tx, ev schema.NormalizedEvent, now string) error {
	if ev.Quota == nil {
		return nil
	}
	q := ev.Quota
	profileID := q.AccountProfileID
	if profileID == "" {
		profileID = ev.AccountProfileID
	}
	if profileID == "" {
		profileID = redact.OpaqueProfileID(ev.Provider, "")
	}
	return insertQuotaTx(ctx, tx, ev.Provider, profileID, ev.DedupKey, *q, now)
}

func insertQuotaTx(ctx context.Context, tx *sql.Tx, provider, profileID, dedupKey string, q schema.QuotaPayload, now string) error {
	for _, w := range q.Windows {
		bucket := w.Bucket
		if bucket == "" {
			bucket = "default"
		}
		qDedup := fmt.Sprintf("%s:%s:%s:%s", dedupKey, profileID, bucket, w.WindowID)
		qID := deterministicID("qta", qDedup)
		_, err := tx.ExecContext(ctx, `
			INSERT INTO quota_snapshots (
				quota_id, dedup_key, provider, account_profile_id, rate_limit_bucket,
				plan_type, window_id, duration_seconds, utilization_pct, resets_at_utc,
				status, overage_enabled, is_using_overage, source, observed_at_utc
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			qID, qDedup, provider, profileID, bucket,
			q.PlanType, w.WindowID, w.DurationSeconds, w.UtilizationPct, w.ResetsAtUTC,
			w.Status, boolPtrToNullInt(q.OverageEnabled), boolPtrToNullInt(q.IsUsingOverage),
			q.Source, now,
		)
		if err != nil {
			if isUniqueDedupConflict(err, "quota_snapshots.dedup_key") {
				continue
			}
			return fmt.Errorf("insert quota_snapshot: %w", err)
		}
	}
	return nil
}

const sessionColumns = `
	session_id, provider, COALESCE(provider_version, ''), COALESCE(account_profile_id, ''), COALESCE(provider_session_id, ''),
	management_state, state, process_exit_code, task_outcome,
	control_requested_action, control_confirmed_outcome,
	COALESCE(repo_id, ''), worktree_path, COALESCE(branch, ''), COALESCE(model, ''),
	pid, pgid, process_start_ticks, process_boot_id, runtime_driver_id,
	reported_sandbox_json, verified_enforcement_json,
	COALESCE(title, ''), COALESCE(access_mode, ''), COALESCE(requested_runtime, ''), run_seq,
	created_at_utc, updated_at_utc, COALESCE(ended_at_utc, ''), COALESCE(process_started_at_utc, '')`

func scanSession(row interface{ Scan(...any) error }) (SessionRecord, error) {
	var r SessionRecord
	err := row.Scan(
		&r.SessionID, &r.Provider, &r.ProviderVersion, &r.AccountProfileID, &r.ProviderSessionID,
		&r.ManagementState, &r.State, &r.ProcessExitCode, &r.TaskOutcome,
		&r.ControlRequestedAction, &r.ControlConfirmedOutcome,
		&r.RepoID, &r.WorktreePath, &r.Branch, &r.Model,
		&r.PID, &r.PGID, &r.ProcessStartTicks, &r.ProcessBootID, &r.RuntimeDriverID,
		&r.ReportedSandboxJSON, &r.VerifiedEnforcementJSON,
		&r.Title, &r.AccessMode, &r.RequestedRuntime, &r.RunSeq,
		&r.CreatedAtUTC, &r.UpdatedAtUTC, &r.EndedAtUTC, &r.ProcessStartedAtUTC,
	)
	return r, err
}

// GetSession retrieves a session row by supervisor session ID.
func (s *SQLiteStore) GetSession(ctx context.Context, sessionID string) (SessionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return scanSession(s.db.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE session_id = ?`, sessionID))
}

func (s *SQLiteStore) querySessions(ctx context.Context, tail string, args ...any) ([]SessionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT `+sessionColumns+` FROM sessions `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionRecord
	for rows.Next() {
		r, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListSessions returns the most recently updated sessions first.
func (s *SQLiteStore) ListSessions(ctx context.Context, limit int) ([]SessionRecord, error) {
	return s.querySessions(ctx, `ORDER BY updated_at_utc DESC LIMIT ?`, limit)
}

// GetSessionUsageSummary computes authoritative session usage without summing cumulative snapshots
// or double-counting per-message usage with terminal model/turn summaries.
func (s *SQLiteStore) GetSessionUsageSummary(ctx context.Context, sessionID string) (UsageSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var sum UsageSummary
	sum.SessionID = sessionID

	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM usage_snapshots WHERE session_id = ?`, sessionID).Scan(&sum.SnapshotCount); err != nil {
		return sum, err
	}
	if sum.SnapshotCount == 0 {
		sum.CostBasis = schema.CostBasisUnavailable
		sum.BillingStatus = schema.BillingUnavailable
		return sum, nil
	}

	// Priority 1: Latest authoritative session/model/turn cumulative snapshot (e.g. Claude result.modelUsage or Codex cumulative total).
	row := s.db.QueryRowContext(ctx, `
		SELECT observed_at_utc, provider, COALESCE(model, ''), usage_scope,
		       cum_total_tokens, cum_input_tokens, cum_cached_input_tokens, cum_cache_write_tokens, cum_output_tokens, cum_reasoning_tokens,
		       context_window_tokens, cost_usd, cost_basis, billing_status
		FROM usage_snapshots
		WHERE session_id = ? AND usage_scope IN ('session', 'model', 'turn')
		  AND (cum_input_tokens IS NOT NULL OR cum_total_tokens IS NOT NULL)
		ORDER BY CASE usage_scope WHEN 'model' THEN 1 WHEN 'session' THEN 2 ELSE 3 END, observed_at_utc DESC, rowid DESC
		LIMIT 1
	`, sessionID)

	var scope, costBasis, billing, observedAt string
	var cTot, cIn, cCacheIn, cCacheW, cOut, cReas, ctxWin sql.NullInt64
	var costUSD sql.NullFloat64
	err := row.Scan(&observedAt, &sum.Provider, &sum.Model, &scope, &cTot, &cIn, &cCacheIn, &cCacheW, &cOut, &cReas, &ctxWin, &costUSD, &costBasis, &billing)
	if err == nil && scope == string(schema.UsageScopeModel) {
		// One Claude result reports each model separately: add those rows, and only those.
		err = s.db.QueryRowContext(ctx, `
			SELECT GROUP_CONCAT(model, ', '), SUM(cum_total_tokens), SUM(cum_input_tokens), SUM(cum_cached_input_tokens),
			       SUM(cum_cache_write_tokens), SUM(cum_output_tokens), SUM(cum_reasoning_tokens), SUM(cost_usd)
			FROM usage_snapshots WHERE session_id = ? AND usage_scope = 'model' AND observed_at_utc = ?
		`, sessionID, observedAt).Scan(&sum.Model, &cTot, &cIn, &cCacheIn, &cCacheW, &cOut, &cReas, &costUSD)
	}
	if err == nil {
		sum.ObservedAtUTC = observedAt
		sum.AuthoritativeScope = schema.UsageScope(scope)
		sum.TotalTokens = nullInt64Ptr(cTot)
		sum.InputTokens = nullInt64Ptr(cIn)
		sum.CachedInputTokens = nullInt64Ptr(cCacheIn)
		sum.CacheWriteTokens = nullInt64Ptr(cCacheW)
		sum.OutputTokens = nullInt64Ptr(cOut)
		sum.ReasoningTokens = nullInt64Ptr(cReas)
		sum.ContextWindowTokens = nullInt64Ptr(ctxWin)
		sum.CostUSD = nullFloat64Ptr(costUSD)
		sum.CostBasis = schema.CostBasis(costBasis)
		sum.BillingStatus = schema.BillingStatus(billing)
		return sum, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return sum, err
	}

	// Priority 2: Sum strictly deduplicated message-scope step rows (never mixed with cumulative rows).
	row = s.db.QueryRowContext(ctx, `
		SELECT provider, COALESCE(MAX(model), ''),
		       SUM(step_input_tokens), SUM(step_cached_input_tokens), SUM(step_cache_write_tokens), SUM(step_output_tokens), SUM(step_reasoning_tokens),
		       MAX(context_window_tokens)
		FROM usage_snapshots
		WHERE session_id = ? AND usage_scope = 'message' AND accounting_mode = 'per_message_deduped'
		GROUP BY provider
	`, sessionID)
	err = row.Scan(&sum.Provider, &sum.Model, &cIn, &cCacheIn, &cCacheW, &cOut, &cReas, &ctxWin)
	if err != nil {
		return sum, err
	}
	sum.AuthoritativeScope = schema.UsageScopeMessage
	sum.InputTokens = nullInt64Ptr(cIn)
	sum.CachedInputTokens = nullInt64Ptr(cCacheIn)
	sum.CacheWriteTokens = nullInt64Ptr(cCacheW)
	sum.OutputTokens = nullInt64Ptr(cOut)
	sum.ReasoningTokens = nullInt64Ptr(cReas)
	sum.ContextWindowTokens = nullInt64Ptr(ctxWin)
	sum.CostBasis = schema.CostBasisUnavailable
	sum.BillingStatus = schema.BillingUnavailable
	return sum, nil
}

// GetLatestQuotas returns the most recent quota snapshot per (provider, account_profile_id, bucket, window_id).
func (s *SQLiteStore) GetLatestQuotas(ctx context.Context, provider, accountProfileID string) ([]QuotaRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.QueryContext(ctx, `
		SELECT q.provider, q.account_profile_id, q.rate_limit_bucket, q.plan_type,
		       q.window_id, q.duration_seconds, q.utilization_pct, q.resets_at_utc,
		       q.status, q.overage_enabled, q.is_using_overage, q.source, q.observed_at_utc
		FROM quota_snapshots q
		INNER JOIN (
			SELECT provider, account_profile_id, rate_limit_bucket, window_id, MAX(rowid) AS max_id
			FROM quota_snapshots
			WHERE (? = '' OR provider = ?) AND (? = '' OR account_profile_id = ?)
			GROUP BY provider, account_profile_id, rate_limit_bucket, window_id
		) latest ON q.rowid = latest.max_id
		ORDER BY q.provider, q.rate_limit_bucket, q.window_id
	`, provider, provider, accountProfileID, accountProfileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []QuotaRecord
	for rows.Next() {
		var r QuotaRecord
		var plan, resets, status sql.NullString
		var dur, overEn, overUse sql.NullInt64
		var util sql.NullFloat64
		if err := rows.Scan(
			&r.Provider, &r.AccountProfileID, &r.RateLimitBucket, &plan,
			&r.WindowID, &dur, &util, &resets,
			&status, &overEn, &overUse, &r.Source, &r.ObservedAtUTC,
		); err != nil {
			return nil, err
		}
		if plan.Valid {
			r.PlanType = &plan.String
		}
		r.DurationSeconds = nullInt64Ptr(dur)
		r.UtilizationPct = nullFloat64Ptr(util)
		if resets.Valid {
			r.ResetsAtUTC = &resets.String
		}
		if status.Valid {
			r.Status = &status.String
		}
		r.OverageEnabled = nullIntToBoolPtr(overEn)
		r.IsUsingOverage = nullIntToBoolPtr(overUse)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ToolExecutionRecord mirrors one correlated row from tool_executions for reporting.
type ToolExecutionRecord struct {
	ToolID             string
	SessionID          string
	ProviderToolCallID string
	ToolName           string
	Category           string
	Summary            string
	Status             string
	StatusProvenance   string // "inferred" when the supervisor, not the provider, settled this tool
	StatusReason       string // set only for inferred statuses, e.g. "turn_interrupted"
	SideEffects        string // "uncertain" when the tool may have partially executed; "" = not assessed
	TurnID             string
	StartedAtUTC       string
	CompletedAtUTC     string // empty unless the provider reported completion
	ExitCode           *int
	DurationMS         *int64 // running only
	ApprovalWaitMS     *int64
	CombinedMS         *int64 // recorded before the two were kept apart
	ChannelsSeenJSON   string
}

// ListToolExecutions returns all correlated tool executions for a session ordered by start time.
func (s *SQLiteStore) ListToolExecutions(ctx context.Context, sessionID string) ([]ToolExecutionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `
		SELECT tool_id, session_id, provider_tool_call_id, tool_name, category,
		       COALESCE(command_or_target_summary, ''), status, exit_code, duration_ms, approval_wait_ms, combined_ms, channels_seen_json,
		       status_provenance, COALESCE(status_reason, ''), COALESCE(side_effects, ''), COALESCE(turn_id, ''), started_at_utc, COALESCE(completed_at_utc, '')
		FROM tool_executions
		WHERE session_id = ?
		ORDER BY started_at_utc, rowid
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ToolExecutionRecord
	for rows.Next() {
		var r ToolExecutionRecord
		var ec, dur sql.NullInt64
		if err := rows.Scan(&r.ToolID, &r.SessionID, &r.ProviderToolCallID, &r.ToolName, &r.Category, &r.Summary, &r.Status, &ec, &dur, &r.ApprovalWaitMS, &r.CombinedMS, &r.ChannelsSeenJSON,
			&r.StatusProvenance, &r.StatusReason, &r.SideEffects, &r.TurnID, &r.StartedAtUTC, &r.CompletedAtUTC); err != nil {
			return nil, err
		}
		if ec.Valid {
			v := int(ec.Int64)
			r.ExitCode = &v
		}
		if dur.Valid {
			v := dur.Int64
			r.DurationMS = &v
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CountEventsBySession returns total normalized events and any cross-provider mismatch count.
func (s *SQLiteStore) CountEventsBySession(ctx context.Context, sessionID, expectedProvider string) (total int, mismatched int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err = s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM events WHERE session_id = ?`, sessionID).Scan(&total); err != nil {
		return 0, 0, err
	}
	if err = s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM events WHERE session_id = ? AND provider != ?`, sessionID, expectedProvider).Scan(&mismatched); err != nil {
		return 0, 0, err
	}
	return total, mismatched, nil
}

// UpdateProcessInfo records owned PID/PGID and optional exit code on a session row.
func (s *SQLiteStore) UpdateProcessInfo(ctx context.Context, sessionID string, pid, pgid int, exitCode *int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
		UPDATE sessions
		SET pid = COALESCE(NULLIF(?, 0), pid),
		    pgid = COALESCE(NULLIF(?, 0), pgid),
		    process_exit_code = COALESCE(?, process_exit_code),
		    process_started_at_utc = COALESCE(process_started_at_utc, ?),
		    updated_at_utc = ?
		WHERE session_id = ?
	`, pid, pgid, exitCode, now, now, sessionID)
	return err
}

// UpdateProcessIdentity records verified (PID, PGID, StartTicks, BootID) for safe crash reconciliation.
func (s *SQLiteStore) UpdateProcessIdentity(ctx context.Context, sessionID string, pid, pgid int, startTicks *int64, bootID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
		UPDATE sessions
		SET pid = ?,
		    pgid = ?,
		    process_start_ticks = ?,
		    process_boot_id = ?,
		    process_started_at_utc = COALESCE(process_started_at_utc, ?),
		    updated_at_utc = ?
		WHERE session_id = ?
	`, pid, pgid, startTicks, nullStr(bootID), now, now, sessionID)
	return err
}

// ListNonTerminalSessions returns all sessions whose state is not completed/failed/cancelled.
func (s *SQLiteStore) ListNonTerminalSessions(ctx context.Context) ([]SessionRecord, error) {
	return s.querySessions(ctx, `WHERE state NOT IN ('completed', 'failed', 'cancelled') ORDER BY created_at_utc`)
}

// ClearProcessIdentity removes live PID/PGID/start-ticks without fabricating an exit code (used for unknown/vanished crashes).
func (s *SQLiteStore) ClearProcessIdentity(ctx context.Context, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
		UPDATE sessions
		SET pid = NULL, pgid = NULL, process_start_ticks = NULL, updated_at_utc = ?
		WHERE session_id = ?
	`, now, sessionID)
	return err
}

// IntegrityCheck runs SQLite PRAGMA integrity_check and returns the result string ("ok" when healthy).
func (s *SQLiteStore) IntegrityCheck(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var res string
	err := s.db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&res)
	return res, err
}

// MarkProcessExited clears live PID/PGID so an exited resumable session is never mistaken for a live OS process,
// while recording process_exit_code and preserving provider_session_id for future resume.
func (s *SQLiteStore) MarkProcessExited(ctx context.Context, sessionID string, exitCode int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
		UPDATE sessions
		SET pid = NULL,
		    pgid = NULL,
		    process_exit_code = ?,
		    updated_at_utc = ?
		WHERE session_id = ?
	`, exitCode, now, sessionID)
	return err
}

// GetSessionActivityWindow returns the earliest and latest observed event timestamps for a session.
func (s *SQLiteStore) GetSessionActivityWindow(ctx context.Context, sessionID string) (firstUTC, lastUTC string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var f, l sql.NullString
	err = s.db.QueryRowContext(ctx, `
		SELECT MIN(occurred_at_utc), MAX(occurred_at_utc)
		FROM events
		WHERE session_id = ? AND provenance = 'observed'
	`, sessionID).Scan(&f, &l)
	return f.String, l.String, err
}

// CountRows is a small helper for verification tests.
func (s *SQLiteStore) CountRows(ctx context.Context, table string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch table {
	case "sessions", "turns", "tool_executions", "events", "usage_snapshots", "quota_snapshots":
	default:
		return 0, fmt.Errorf("invalid table %q", table)
	}
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(1) FROM "+table).Scan(&n)
	return n, err
}

func deterministicID(prefix, key string) string {
	sum := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(sum[:8]))
}

func isUniqueDedupConflict(err error, col string) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed: "+col)
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func redactOptStr(s *string) any {
	if s == nil || *s == "" {
		return nil
	}
	return redact.String(*s)
}

func boolPtrToNullInt(b *bool) any {
	if b == nil {
		return nil
	}
	if *b {
		return 1
	}
	return 0
}

func nullIntToBoolPtr(n sql.NullInt64) *bool {
	if !n.Valid {
		return nil
	}
	v := n.Int64 != 0
	return &v
}

func nullInt64Ptr(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
}

func nullFloat64Ptr(f sql.NullFloat64) *float64 {
	if !f.Valid {
		return nil
	}
	v := f.Float64
	return &v
}

func asInt(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case int64:
		return int(t), true
	case float64:
		return int(t), true
	default:
		return 0, false
	}
}

func asInt64(v any) (int64, bool) {
	switch t := v.(type) {
	case int:
		return int64(t), true
	case int64:
		return t, true
	case float64:
		return int64(t), true
	default:
		return 0, false
	}
}
