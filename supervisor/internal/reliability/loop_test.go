package reliability

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"agent-supervisor/internal/schema"
)

func initDisposableGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	run("init", "-b", "main")
	run("config", "user.name", "Test Bot")
	run("config", "user.email", "bot@example.invalid")
	_ = os.MkdirAll(filepath.Join(dir, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "src", "calc.py"), []byte("def divide(a, b): return a / b\n"), 0o644)
	run("add", ".")
	run("commit", "-m", "init")
	return dir
}

func TestLoopDetectorStuckVsIterativeDebuggingNoiseAndMultiSession(t *testing.T) {
	repo := initDisposableGitRepo(t)
	det := NewLoopDetector(3)

	ws1, err := ComputeWorkspaceFingerprint(repo)
	if err != nil {
		t.Fatalf("fingerprint 1: %v", err)
	}

	// 1. Writing generated noise (__pycache__/calc.cpython-312.pyc) MUST NOT change workspace fingerprint!
	_ = os.MkdirAll(filepath.Join(repo, "src", "__pycache__"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, "src", "__pycache__", "calc.cpython-312.pyc"), []byte("bytecode-v1"), 0o644)
	wsAfterNoise, err := ComputeWorkspaceFingerprint(repo)
	if err != nil {
		t.Fatalf("fingerprint after noise: %v", err)
	}
	if wsAfterNoise != ws1 {
		t.Fatalf("generated __pycache__ artifact falsely changed workspace fingerprint: %s != %s", wsAfterNoise, ws1)
	}

	// 2. Duplicate lifecycle events (same provider_tool_call_id from stream + hook) MUST NOT inflate retry count!
	if ev := det.Observe(CommandOutcome{SessionID: "sess_1", Provider: "claude-code", ProviderToolCallID: "call_1", CommandSummary: "python3 -m unittest", Failed: true, WorkspaceHash: ws1}); ev != nil {
		t.Fatalf("unexpected alert on attempt 1")
	}
	if ev := det.Observe(CommandOutcome{SessionID: "sess_1", Provider: "claude-code", ProviderToolCallID: "call_1", CommandSummary: "python3 -m unittest", Failed: true, WorkspaceHash: ws1}); ev != nil {
		t.Fatalf("duplicate tool_call_id inflated count")
	}
	if ev := det.Observe(CommandOutcome{SessionID: "sess_1", Provider: "claude-code", ProviderToolCallID: "call_2", CommandSummary: "python3 -m unittest", Failed: true, WorkspaceHash: wsAfterNoise}); ev != nil {
		t.Fatalf("unexpected alert on attempt 2")
	}

	// 3. Different session executing the identical failing command MUST NOT inflate sess_1!
	if ev := det.Observe(CommandOutcome{SessionID: "sess_2", Provider: "codex", ProviderToolCallID: "exec_1", CommandSummary: "python3 -m unittest", Failed: true, WorkspaceHash: ws1}); ev != nil {
		t.Fatalf("unexpected alert on sess_2 attempt 1")
	}

	// 4. Third identical failure in sess_1 with no meaningful source change -> alert-only event!
	alert := det.Observe(CommandOutcome{SessionID: "sess_1", Provider: "claude-code", ProviderToolCallID: "call_3", CommandSummary: "python3 -m unittest", Failed: true, WorkspaceHash: wsAfterNoise})
	if alert == nil || alert.EventType != schema.EventReliabilityLoopDetected || alert.Payload["action"] != "alert_only" {
		t.Fatalf("expected alert_only loop_detected on attempt 3, got %+v", alert)
	}

	// 5. Legitimate iterative debugging: modifying tracked source OR adding a relevant untracked source file resets streak -> 0 false positives!
	_ = os.WriteFile(filepath.Join(repo, "src", "calc.py"), []byte("def divide(a, b):\n    if b == 0: raise ValueError()\n    return a / b\n"), 0o644)
	wsAfterEdit, _ := ComputeWorkspaceFingerprint(repo)
	if wsAfterEdit == ws1 {
		t.Fatalf("tracked source edit failed to change workspace fingerprint")
	}
	if ev := det.Observe(CommandOutcome{SessionID: "sess_1", Provider: "claude-code", ProviderToolCallID: "call_4", CommandSummary: "python3 -m unittest", Failed: true, WorkspaceHash: wsAfterEdit}); ev != nil {
		t.Fatalf("false-positive alert after meaningful tracked source edit")
	}

	_ = os.WriteFile(filepath.Join(repo, "src", "helper.py"), []byte("def check(): return True\n"), 0o644)
	wsAfterUntracked, _ := ComputeWorkspaceFingerprint(repo)
	if wsAfterUntracked == wsAfterEdit {
		t.Fatalf("relevant untracked source file failed to change workspace fingerprint")
	}
	if ev := det.Observe(CommandOutcome{SessionID: "sess_1", Provider: "claude-code", ProviderToolCallID: "call_5", CommandSummary: "python3 -m unittest", Failed: true, WorkspaceHash: wsAfterUntracked}); ev != nil {
		t.Fatalf("false-positive alert after adding relevant untracked source file")
	}
}

// An agent can leave links and huge files behind. Looking for progress must not follow or load them.
func TestFingerprintIgnoresLinksAndHugeFiles(t *testing.T) {
	dir := t.TempDir()
	for _, a := range [][]string{{"init", "-q"}, {"-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "i"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	_ = os.Symlink("/dev/zero", dir+"/endless")
	_ = os.WriteFile(dir+"/big", nil, 0o644)
	_ = os.Truncate(dir+"/big", 1<<40)
	done := make(chan string, 1)
	go func() { fp, _ := ComputeWorkspaceFingerprint(dir); done <- fp }()
	select {
	case fp := <-done:
		_ = os.WriteFile(dir+"/new.go", []byte("x"), 0o644)
		if next, err := ComputeWorkspaceFingerprint(dir); err != nil || next == fp {
			t.Errorf("a new file made no difference: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the fingerprint never finished")
	}
}
