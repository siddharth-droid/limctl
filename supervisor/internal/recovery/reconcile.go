package recovery

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

// ProcessIdentity captures the verified OS identity tuple required before assuming a stored PID
// still belongs to the same supervisor-launched agent process.
type ProcessIdentity struct {
	PID        int
	StartTicks int64
	BootID     string
}

// ProcessInspector abstracts OS /proc inspection for deterministic cross-platform testing.
type ProcessInspector interface {
	CurrentBootID() (string, error)
	InspectPID(pid int) (startTicks int64, alive bool, err error)
}

// LinuxProcInspector reads /proc/sys/kernel/random/boot_id and /proc/<pid>/stat field 22 (starttime).
// Strictly read-only: never reads /proc/<pid>/environ or private memory.
type LinuxProcInspector struct{}

func (LinuxProcInspector) CurrentBootID() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func (LinuxProcInspector) InspectPID(pid int) (int64, bool, error) {
	if pid <= 0 {
		return 0, false, nil
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	ticks, err := ParseProcStatStartTicks(string(b))
	if err != nil {
		return 0, false, err
	}
	return ticks, true, nil
}

// ParseProcStatStartTicks extracts field 22 (starttime in clock ticks since boot) from /proc/<pid>/stat,
// safely handling comm names containing spaces or parentheses by locating the last ')'.
func ParseProcStatStartTicks(statContent string) (int64, error) {
	idx := strings.LastIndex(statContent, ")")
	if idx < 0 || idx+2 >= len(statContent) {
		return 0, fmt.Errorf("malformed /proc/stat line")
	}
	fields := strings.Fields(statContent[idx+2:])
	// Field 3 ('state') is fields[0], so field 22 ('starttime') is fields[19].
	if len(fields) < 20 {
		return 0, fmt.Errorf("insufficient /proc/stat fields: %d", len(fields))
	}
	return strconv.ParseInt(fields[19], 10, 64)
}

// VerifyIdentity checks PID + StartTicks + BootID together. Never matches on PID alone.
func VerifyIdentity(inspector ProcessInspector, rec store.SessionRecord) (sameProcess bool, reason string) {
	if rec.PID == nil || *rec.PID <= 0 {
		return false, "no_live_pid_recorded"
	}
	if rec.ProcessStartTicks == nil || rec.ProcessBootID == nil || *rec.ProcessBootID == "" {
		// Refuse to assume ownership based on PID alone (prevents terminating recycled PIDs).
		return false, "incomplete_process_identity_tuple"
	}
	bootID, err := inspector.CurrentBootID()
	if err != nil || bootID == "" {
		return false, "boot_id_unavailable"
	}
	if bootID != *rec.ProcessBootID {
		return false, "host_rebooted_boot_id_mismatch"
	}
	ticks, alive, err := inspector.InspectPID(*rec.PID)
	if err != nil {
		return false, "pid_inspection_error"
	}
	if !alive {
		return false, "process_not_alive"
	}
	if ticks != *rec.ProcessStartTicks {
		return false, "pid_recycled_start_ticks_mismatch"
	}
	return true, "verified_live_process"
}

// ReconcileSummary reports the exact outcome of startup crash reconciliation.
type ReconcileSummary struct {
	Checked  int
	Detached int
	Unknown  int
	Skipped  int
}

// ReconcileOnStartup inspects all non-terminal sessions in SQLite after a restart or crash.
// - Never automatically replays or retries any uncertain operation.
// - Never terminates any process based solely on a stored PID.
// - Idempotent across repeated restarts (deterministic dedup_key per recovery transition).
func ReconcileOnStartup(ctx context.Context, st *store.SQLiteStore, inspector ProcessInspector) (ReconcileSummary, error) {
	var sum ReconcileSummary
	sessions, err := st.ListNonTerminalSessions(ctx)
	if err != nil {
		return sum, fmt.Errorf("list non-terminal sessions: %w", err)
	}
	return reconcile(ctx, st, inspector, sessions)
}

// ReconcileDetached re-checks only sessions already known to be detached, so it is safe to call while
// this supervisor runs other sessions. A detached process that has gone makes its session unknown.
func ReconcileDetached(ctx context.Context, st *store.SQLiteStore, inspector ProcessInspector) (ReconcileSummary, error) {
	all, err := st.ListNonTerminalSessions(ctx)
	if err != nil {
		return ReconcileSummary{}, err
	}
	var detached []store.SessionRecord
	for _, rec := range all {
		if rec.State == schema.SessionDetached {
			detached = append(detached, rec)
		}
	}
	return reconcile(ctx, st, inspector, detached)
}

func reconcile(ctx context.Context, st *store.SQLiteStore, inspector ProcessInspector, sessions []store.SessionRecord) (ReconcileSummary, error) {
	var sum ReconcileSummary
	for _, rec := range sessions {
		sum.Checked++
		// Resumable sessions whose process already exited cleanly stay untouched: idle, or interrupted
		// with the interruption confirmed. Marking them unknown would make them impossible to resume.
		if (rec.State == schema.SessionAwaitingInput || rec.State == schema.SessionInterrupted) && rec.PID == nil {
			sum.Skipped++
			continue
		}
		// Already reconciled as unknown: nothing further to change automatically.
		if rec.State == schema.SessionUnknown {
			sum.Skipped++
			continue
		}

		aliveSame, reason := VerifyIdentity(inspector, rec)
		if aliveSame {
			if rec.State == schema.SessionDetached {
				sum.Skipped++
				continue
			}
			_, err := st.IngestEvent(ctx, schema.NormalizedEvent{
				DedupKey:            fmt.Sprintf("recovery:%s:detached:%d:%d", rec.SessionID, *rec.PID, *rec.ProcessStartTicks),
				OccurredAtUTC:       time.Now().UTC(),
				SupervisorSessionID: rec.SessionID,
				Provider:            rec.Provider,
				AccountProfileID:    rec.AccountProfileID,
				ProviderSessionID:   rec.ProviderSessionID,
				Channel:             schema.ChannelSupervisor,
				Provenance:          schema.ProvenanceInferred,
				EventType:           schema.EventSessionRecovered,
				Payload: map[string]any{
					"to_state":     string(schema.SessionDetached),
					"task_outcome": string(schema.TaskOutcomeUncertain),
					"reason":       reason,
				},
			})
			if err != nil {
				return sum, err
			}
			sum.Detached++
			continue
		}

		// No turn was running, so nothing about the finished work became uncertain. Only the idle process
		// is gone.
		if rec.State == schema.SessionAwaitingInput || rec.State == schema.SessionInterrupted {
			if err := st.ClearProcessIdentity(ctx, rec.SessionID); err != nil {
				return sum, err
			}
			sum.Skipped++
			continue
		}

		// Process is gone, rebooted, recycled, or lacked full identity tuple -> mark unknown + uncertain, clear PID.
		if err := st.ClearProcessIdentity(ctx, rec.SessionID); err != nil {
			return sum, err
		}
		_, err := st.IngestEvent(ctx, schema.NormalizedEvent{
			DedupKey:            fmt.Sprintf("recovery:%s:unknown:%s:r%d", rec.SessionID, reason, rec.RunSeq),
			OccurredAtUTC:       time.Now().UTC(),
			SupervisorSessionID: rec.SessionID,
			Provider:            rec.Provider,
			AccountProfileID:    rec.AccountProfileID,
			ProviderSessionID:   rec.ProviderSessionID,
			Channel:             schema.ChannelSupervisor,
			Provenance:          schema.ProvenanceInferred,
			EventType:           schema.EventSessionRecovered,
			Payload: map[string]any{
				"to_state":     string(schema.SessionUnknown),
				"task_outcome": string(schema.TaskOutcomeUncertain),
				"reason":       reason,
			},
		})
		if err != nil {
			return sum, err
		}
		sum.Unknown++
	}
	return sum, nil
}
