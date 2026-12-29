package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"agent-supervisor/internal/schema"
)

// This file holds supervisor inferences made inside the ingest transaction of the provider event
// that triggered them, so the event and its consequences commit or roll back together.

// insertDerivedEventTx appends a supervisor-inferred event caused by src. Payloads are built only
// from supervisor constants and already-redacted columns.
func insertDerivedEventTx(ctx context.Context, tx *sql.Tx, src schema.NormalizedEvent, evType schema.EventType, dedup, turnID, toolID string, payload map[string]any) error {
	payload["trigger_event_id"] = src.EventID
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO events (
			event_id, dedup_key, schema_version, occurred_at_utc, ingested_at_utc,
			session_id, turn_id, tool_id, provider, account_profile_id,
			channel, provenance, event_type, payload_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(dedup_key) DO NOTHING
	`,
		deterministicID("evt", dedup), dedup, schema.SchemaVersionV1,
		src.OccurredAtUTC.UTC().Format(time.RFC3339Nano), src.IngestedAtUTC.UTC().Format(time.RFC3339Nano),
		src.SupervisorSessionID, nullStr(turnID), nullStr(toolID), src.Provider, nullStr(src.AccountProfileID),
		string(schema.ChannelSupervisor), string(schema.ProvenanceInferred), string(evType), string(b),
	)
	if err != nil {
		return fmt.Errorf("insert derived %s: %w", evType, err)
	}
	return nil
}

// inferredToolStatus says what a turn's end implies for tools that never reported a result.
// A normally completed turn implies nothing (the provider may leave work running), so ok is false.
func inferredToolStatus(state schema.TurnState) (status schema.ToolStatus, ok bool) {
	switch state {
	// Interrupting a turn does not stop its command: Codex 0.177.3 was observed leaving it running
	// until app-server exits. So "cancelled" would be a guess, and a wrong one.
	case schema.TurnInterrupted, schema.TurnCancelled, schema.TurnFailed:
		return schema.ToolStatusUnknown, true
	}
	return "", false
}

func reconcileToolsAfterTurnTx(ctx context.Context, tx *sql.Tx, src schema.NormalizedEvent, turnID string, state schema.TurnState) error {
	status, ok := inferredToolStatus(state)
	if !ok {
		return nil
	}
	return reconcileInFlightToolsTx(ctx, tx, src, turnID, status, "turn_"+string(state))
}

// reconcileInFlightToolsTx settles tools still requested/running, for one turn or (turnID == "")
// the whole session. It records an inference only: no exit code, duration or completion time is
// invented, side effects are marked uncertain, and nothing is retried.
func reconcileInFlightToolsTx(ctx context.Context, tx *sql.Tx, src schema.NormalizedEvent, turnID string, status schema.ToolStatus, reason string) error {
	// Tools are also matched through events, because a tool can be seen before its turn row exists.
	rows, err := tx.QueryContext(ctx, `
		SELECT tool_id, status, COALESCE(turn_id, '') FROM tool_executions
		WHERE session_id = ?1 AND status IN ('requested', 'running')
		  AND (?2 = '' OR turn_id = ?2 OR tool_id IN (
		      SELECT tool_id FROM events WHERE session_id = ?1 AND turn_id = ?2 AND tool_id IS NOT NULL))
		ORDER BY rowid
	`, src.SupervisorSessionID, turnID)
	if err != nil {
		return fmt.Errorf("list in-flight tools: %w", err)
	}
	type inFlight struct{ id, status, turnID string }
	var tools []inFlight
	for rows.Next() {
		var t inFlight
		if err := rows.Scan(&t.id, &t.status, &t.turnID); err != nil {
			_ = rows.Close()
			return err
		}
		tools = append(tools, t)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, t := range tools {
		if turnID != "" {
			t.turnID = turnID
		}
		if err := insertDerivedEventTx(ctx, tx, src, schema.EventToolReconciled, "reconcile:"+t.id+":"+reason, t.turnID, t.id, map[string]any{
			"previous_status": t.status,
			"status":          string(status),
			"reason":          reason,
			"side_effects":    schema.SideEffectsUncertain,
		}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tool_executions
			SET status = ?, status_provenance = ?, status_reason = ?, side_effects = ?,
			    turn_id = COALESCE(turn_id, (SELECT turn_id FROM turns WHERE turn_id = ?))
			WHERE tool_id = ?
		`, string(status), string(schema.ProvenanceInferred), reason, schema.SideEffectsUncertain, t.turnID, t.id); err != nil {
			return fmt.Errorf("reconcile tool: %w", err)
		}
	}
	return nil
}

// reconcileLateToolTx handles a tool first seen in flight after its turn or session already ended.
func reconcileLateToolTx(ctx context.Context, tx *sql.Tx, ev schema.NormalizedEvent) error {
	if ev.SupervisorTurnID != "" {
		var state string
		err := tx.QueryRowContext(ctx, `SELECT state FROM turns WHERE turn_id = ?`, ev.SupervisorTurnID).Scan(&state)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := reconcileToolsAfterTurnTx(ctx, tx, ev, ev.SupervisorTurnID, schema.TurnState(state)); err != nil {
			return err
		}
	}
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM sessions WHERE session_id = ?`, ev.SupervisorSessionID).Scan(&raw); err != nil {
		return err
	}
	if s := schema.SessionState(raw); s.IsTerminal() || s == schema.SessionUnknown {
		return reconcileInFlightToolsTx(ctx, tx, ev, "", schema.ToolStatusUnknown, "session_"+raw)
	}
	return nil
}

// resumeIdleSessionTx marks an idle or interrupted session running when a genuinely new turn starts.
// Without it, an interrupted session could never reach awaiting_input again.
func resumeIdleSessionTx(ctx context.Context, tx *sql.Tx, ev schema.NormalizedEvent, turnID string) error {
	var from string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM sessions WHERE session_id = ?`, ev.SupervisorSessionID).Scan(&from); err != nil {
		return err
	}
	if s := schema.SessionState(from); s != schema.SessionAwaitingInput && s != schema.SessionInterrupted {
		return nil
	}
	if err := insertDerivedEventTx(ctx, tx, ev, schema.EventSessionStateChanged, "session_running:"+turnID, turnID, "", map[string]any{
		"from_state": from,
		"to_state":   string(schema.SessionRunning),
		"reason":     "turn_started",
	}); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET state = ?, task_outcome = 'pending', updated_at_utc = ? WHERE session_id = ?`,
		string(schema.SessionRunning), ev.OccurredAtUTC.UTC().Format(time.RFC3339Nano), ev.SupervisorSessionID)
	return err
}
