package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"agent-supervisor/internal/schema"
)

// materializeResumeTx starts a new run on an existing session row, keeping its history.
func materializeResumeTx(ctx context.Context, tx *sql.Tx, ev schema.NormalizedEvent, now string) (transitionErr, fatalErr error) {
	var state schema.SessionState
	var pid *int
	if err := tx.QueryRowContext(ctx, `SELECT state, pid FROM sessions WHERE session_id = ?`, ev.SupervisorSessionID).Scan(&state, &pid); err != nil {
		return nil, err
	}
	if pid != nil {
		return fmt.Errorf("cannot resume: process %d is still recorded", *pid), nil
	}
	if !state.CanResume() {
		return fmt.Errorf("cannot resume from state %q", state), nil
	}
	access, _ := ev.Payload["access_mode"].(string) // the mode of this run; the user may have chosen a narrower one
	_, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET access_mode = COALESCE(NULLIF(?, ''), access_mode), state = 'starting', task_outcome = 'pending', run_seq = run_seq + 1,
		    process_exit_code = NULL, process_start_ticks = NULL, process_boot_id = NULL, process_started_at_utc = NULL,
		    control_requested_action = NULL, control_confirmed_outcome = NULL,
		    ended_at_utc = NULL, updated_at_utc = ?
		WHERE session_id = ?
	`, access, now, ev.SupervisorSessionID)
	return nil, err
}

// EventRecord is one persisted event.
type EventRecord struct {
	Seq           int64
	SessionID     string
	Provider      string
	EventType     string
	Channel       string
	Provenance    string
	OccurredAtUTC string
	TurnID        string
	ToolID        string
	PayloadJSON   string
}

func (s *SQLiteStore) queryEvents(ctx context.Context, tail string, args ...any) ([]EventRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `
		SELECT seq, session_id, provider, event_type, channel, provenance, occurred_at_utc, COALESCE(turn_id, ''), COALESCE(tool_id, ''), payload_json
		FROM events `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EventRecord
	for rows.Next() {
		var r EventRecord
		if err := rows.Scan(&r.Seq, &r.SessionID, &r.Provider, &r.EventType, &r.Channel, &r.Provenance, &r.OccurredAtUTC, &r.TurnID, &r.ToolID, &r.PayloadJSON); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListEvents returns a session's audit trail in ingestion order.
func (s *SQLiteStore) ListEvents(ctx context.Context, sessionID string) ([]EventRecord, error) {
	return s.queryEvents(ctx, `WHERE session_id = ? ORDER BY seq`, sessionID)
}

// ListRecentSessionEvents returns the newest limit events of a session, oldest first.
func (s *SQLiteStore) ListRecentSessionEvents(ctx context.Context, sessionID string, limit int) ([]EventRecord, error) {
	return s.queryEvents(ctx, `WHERE seq IN (SELECT seq FROM events WHERE session_id = ? ORDER BY seq DESC LIMIT ?) ORDER BY seq`, sessionID, limit)
}

// ListEventsAfter returns events of all sessions after seq, in order.
func (s *SQLiteStore) ListEventsAfter(ctx context.Context, seq int64, limit int) ([]EventRecord, error) {
	return s.queryEvents(ctx, `WHERE seq > ? ORDER BY seq LIMIT ?`, seq, limit)
}

// ListEventsByType returns the newest limit events of one type, newest first.
func (s *SQLiteStore) ListEventsByType(ctx context.Context, t schema.EventType, limit int) ([]EventRecord, error) {
	return s.queryEvents(ctx, `WHERE event_type = ? ORDER BY seq DESC LIMIT ?`, string(t), limit)
}

// MaxEventSeq returns the newest event sequence number, or 0.
func (s *SQLiteStore) MaxEventSeq(ctx context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&n)
	return n, err
}

// UndecidedApproval identifies an approval request that never received a recorded decision.
type UndecidedApproval struct{ RequestDedupKey, SessionID, Provider, TurnID, ToolID, PayloadJSON string }

// ListUndecidedApprovals finds requests left open by a supervisor that stopped before deciding them.
func (s *SQLiteStore) ListUndecidedApprovals(ctx context.Context) ([]UndecidedApproval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `
		SELECT dedup_key, session_id, provider, COALESCE(turn_id, ''), COALESCE(tool_id, ''), payload_json FROM events r
		WHERE event_type = 'approval.requested' AND NOT EXISTS (
			SELECT 1 FROM events d WHERE d.dedup_key = replace(r.dedup_key, ':approval.requested', ':approval.decided'))
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UndecidedApproval
	for rows.Next() {
		var u UndecidedApproval
		if err := rows.Scan(&u.RequestDedupKey, &u.SessionID, &u.Provider, &u.TurnID, &u.ToolID, &u.PayloadJSON); err != nil {
			return nil, err
		}
		if strings.HasSuffix(u.RequestDedupKey, ":approval.requested") {
			out = append(out, u)
		}
	}
	return out, rows.Err()
}

// TurnRecord is one turn of a session.
type TurnRecord struct {
	TurnID, State, Outcome, StartedAtUTC, CompletedAtUTC string
	Index                                                int
	DurationMS                                           *int64
}

// ListTurns returns a session's turns in order.
func (s *SQLiteStore) ListTurns(ctx context.Context, sessionID string) ([]TurnRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `
		SELECT turn_id, turn_index, state, turn_outcome, started_at_utc, COALESCE(completed_at_utc, ''), duration_ms
		FROM turns WHERE session_id = ? ORDER BY turn_index`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TurnRecord
	for rows.Next() {
		var t TurnRecord
		if err := rows.Scan(&t.TurnID, &t.Index, &t.State, &t.Outcome, &t.StartedAtUTC, &t.CompletedAtUTC, &t.DurationMS); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DismissAttention hides one attention item. Items describe a specific occurrence, so a new
// occurrence appears again.
func (s *SQLiteStore) DismissAttention(ctx context.Context, itemID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `INSERT INTO attention_dismissals(item_id, dismissed_at_utc) VALUES(?, ?) ON CONFLICT DO NOTHING`,
		itemID, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// DismissedAttention returns the IDs of dismissed items.
func (s *SQLiteStore) DismissedAttention(ctx context.Context) (map[string]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT item_id FROM attention_dismissals`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// SetBaseline records the workspace state at the start of a session.
func (s *SQLiteStore) SetBaseline(ctx context.Context, sessionID, baselineJSON string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET baseline_json = ? WHERE session_id = ?`, baselineJSON, sessionID)
	return err
}

// Baseline returns the recorded workspace state, or "" if there is none.
func (s *SQLiteStore) Baseline(ctx context.Context, sessionID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(baseline_json, '') FROM sessions WHERE session_id = ?`, sessionID).Scan(&b)
	return b, err
}

// SessionsInWorkspace returns the IDs of all sessions that used a workspace.
func (s *SQLiteStore) SessionsInWorkspace(ctx context.Context, root string) ([]string, error) {
	recs, err := s.querySessions(ctx, `WHERE worktree_path = ? ORDER BY created_at_utc DESC LIMIT 200`, root)
	var ids []string
	for _, r := range recs {
		ids = append(ids, r.SessionID)
	}
	return ids, err
}
