package recovery

import (
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

type fakeInspector struct {
	bootID string
	procs  map[int]int64
}

func (f fakeInspector) CurrentBootID() (string, error) { return f.bootID, nil }
func (f fakeInspector) InspectPID(pid int) (int64, bool, error) {
	t, ok := f.procs[pid]
	return t, ok, nil
}

func TestCrashRecoveryDetachedUnknownRecycledPIDAndIdempotentRestarts(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "recovery.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	// 1. Live mock subprocess (on Linux/WSL2 use real LinuxProcInspector + disposable sleep subprocess).
	var insp ProcessInspector
	var livePID int
	var liveTicks int64
	var bootID string

	if runtime.GOOS == "linux" {
		realInsp := LinuxProcInspector{}
		bID, err := realInsp.CurrentBootID()
		if err != nil {
			t.Fatalf("read boot_id: %v", err)
		}
		bootID = bID
		cmd := exec.Command("sleep", "30")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatalf("start mock sleep: %v", err)
		}
		defer func() {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}()
		livePID = cmd.Process.Pid
		ticks, alive, err := realInsp.InspectPID(livePID)
		if err != nil || !alive {
			t.Fatalf("inspect live mock pid %d: alive=%v err=%v", livePID, alive, err)
		}
		liveTicks = ticks
		insp = realInsp
	} else {
		bootID = "boot-synth-01"
		livePID = 4242
		liveTicks = 999111
		insp = fakeInspector{bootID: bootID, procs: map[int]int64{4242: 999111, 5555: 888888}}
	}

	// Session A: Still genuinely alive -> must become 'detached' (uncertain outcome, zero auto-replay).
	_ = st.CreateSession(ctx, store.SessionRecord{SessionID: "sess_live", Provider: "claude-code", State: schema.SessionRunning, WorktreePath: "/tmp/wt1"})
	_ = st.UpdateProcessIdentity(ctx, "sess_live", livePID, livePID, &liveTicks, bootID)

	// Session B: PID recycled (same livePID, different start_ticks!) -> MUST NOT match live process; becomes 'unknown'.
	wrongTicks := liveTicks - 500
	_ = st.CreateSession(ctx, store.SessionRecord{SessionID: "sess_recycled", Provider: "codex", State: schema.SessionRunning, WorktreePath: "/tmp/wt2"})
	_ = st.UpdateProcessIdentity(ctx, "sess_recycled", livePID, livePID, &wrongTicks, bootID)

	// Session C: Host rebooted (different boot_id) -> becomes 'unknown'.
	_ = st.CreateSession(ctx, store.SessionRecord{SessionID: "sess_rebooted", Provider: "codex", State: schema.SessionStarting, WorktreePath: "/tmp/wt3"})
	_ = st.UpdateProcessIdentity(ctx, "sess_rebooted", livePID, livePID, &liveTicks, "older-boot-id")

	// Session D: Clean resumable Codex session (awaiting_input, pid=NULL) -> must be skipped cleanly.
	_ = st.CreateSession(ctx, store.SessionRecord{SessionID: "sess_resumable", Provider: "codex", State: schema.SessionAwaitingInput, TaskOutcome: schema.TaskOutcomeCompleted, WorktreePath: "/tmp/wt4"})

	// Run ReconcileOnStartup 3 times to simulate repeated supervisor restarts.
	sum1, err := ReconcileOnStartup(ctx, st, insp)
	if err != nil {
		t.Fatalf("reconcile pass 1: %v", err)
	}
	if sum1.Detached != 1 || sum1.Unknown != 2 || sum1.Skipped != 1 {
		t.Fatalf("unexpected pass 1 summary: %+v", sum1)
	}
	evCount1, _ := st.CountRows(ctx, "events")
	sessCount1, _ := st.CountRows(ctx, "sessions")

	for pass := 2; pass <= 3; pass++ {
		sumN, err := ReconcileOnStartup(ctx, st, insp)
		if err != nil {
			t.Fatalf("reconcile pass %d: %v", pass, err)
		}
		if sumN.Detached != 0 || sumN.Unknown != 0 {
			t.Fatalf("pass %d should be idempotent (0 new transitions), got %+v", pass, sumN)
		}
	}
	evCount3, _ := st.CountRows(ctx, "events")
	sessCount3, _ := st.CountRows(ctx, "sessions")
	if evCount1 != evCount3 || sessCount1 != sessCount3 {
		t.Fatalf("repeated restarts created duplicates: events %d->%d sessions %d->%d", evCount1, evCount3, sessCount1, sessCount3)
	}

	sLive, _ := st.GetSession(ctx, "sess_live")
	sRecycled, _ := st.GetSession(ctx, "sess_recycled")
	sRebooted, _ := st.GetSession(ctx, "sess_rebooted")
	sResumable, _ := st.GetSession(ctx, "sess_resumable")

	if sLive.State != schema.SessionDetached || sLive.TaskOutcome != schema.TaskOutcomeUncertain {
		t.Fatalf("expected sess_live detached/uncertain, got %+v", sLive)
	}
	if sRecycled.State != schema.SessionUnknown || sRecycled.PID != nil {
		t.Fatalf("expected sess_recycled unknown with cleared PID, got %+v", sRecycled)
	}
	if sRebooted.State != schema.SessionUnknown || sRebooted.PID != nil {
		t.Fatalf("expected sess_rebooted unknown with cleared PID, got %+v", sRebooted)
	}
	if sResumable.State != schema.SessionAwaitingInput || sResumable.TaskOutcome != schema.TaskOutcomeCompleted {
		t.Fatalf("expected sess_resumable untouched, got %+v", sResumable)
	}

	// Verify DB integrity check passes cleanly after recovery.
	ic, err := st.IntegrityCheck(ctx)
	if err != nil || ic != "ok" {
		t.Fatalf("expected PRAGMA integrity_check=ok, got %q (err=%v)", ic, err)
	}
	_ = time.Now()
}

func TestParseProcStatHandlesSpacesAndParensInComm(t *testing.T) {
	line := "1234 (my (weird) proc) S 1 1234 1234 0 -1 4194304 10 0 0 0 1 0 0 0 20 0 1 0 987654321 1000 50"
	ticks, err := ParseProcStatStartTicks(line)
	if err != nil || ticks != 987654321 {
		t.Fatalf("expected start ticks 987654321, got %d (err=%v)", ticks, err)
	}
}
