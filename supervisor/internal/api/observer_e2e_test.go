//go:build linux

package api

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-supervisor/internal/observe"
	"agent-supervisor/internal/supervisor"
)

func (e *env) observed() (v supervisor.Observation) {
	e.t.Helper()
	if code, b := e.request("GET", "/external-agents", nil, &v); code != 200 {
		e.t.Fatalf("external agents: %d %s", code, b)
	}
	return
}

// withHelper replaces the Windows helper with a script, which keeps what it is sent.
func withHelper(t *testing.T, script string) (*env, string) {
	t.Helper()
	root := newRoot(t, "20ms")
	cfg := testConfig(root)
	cfg.Discover, cfg.WindowsHelper = true, filepath.Join(root, "bin", "limctl-winobserve.exe")
	if err := os.WriteFile(cfg.WindowsHelper, []byte("#!/bin/sh\n"+strings.ReplaceAll(script, "ROOT", root)), 0o700); err != nil {
		t.Fatal(err)
	}
	return open(t, cfg, root), root
}

func line(t *testing.T, protocol int, pids ...int) string {
	t.Helper()
	at := time.Now().Add(-time.Hour)
	r := observe.Report{Protocol: protocol, Agents: []observe.Agent{}, Claude: &observe.ClaudeStatus{At: time.Now().Add(20 * time.Second), Sessions: []observe.ClaudeSession{{PID: 41, Status: "busy", Workspace: `D:\shop`}}}}
	for _, p := range pids {
		r.Agents = append(r.Agents, observe.Agent{Key: fmt.Sprintf("windows:%d:1", p), Host: "windows", PID: p, Provider: observe.Claude, Kind: "cli", Confidence: observe.High, StartedAt: &at})
	}
	r.Agents = append(r.Agents, observe.Agent{Key: "wsl:1:1", Host: "wsl", PID: 1, Provider: observe.Codex}) // not the helper's to report
	b, _ := json.Marshal(r)
	return string(b)
}

func TestWindowsAgentsAreSeenAndNeverControlled(t *testing.T) {
	t.Parallel()
	e, root := withHelper(t, `[ "$1" = watch ] || exit 1
printf '%s\n' '`+line(t, observe.Protocol, 41, 42)+`'
while read -r l; do echo "$l" >> ROOT/asked; printf '%s\n' '`+line(t, observe.Protocol, 41, 42)+`'; done
echo closed >> ROOT/asked`)
	windows := func() (out []supervisor.ObservedAgent) {
		for _, a := range e.observed().Agents {
			if a.Host == "windows" {
				out = append(out, a)
			}
		}
		return
	}
	e.wait("Windows agents", func() bool { return len(windows()) == 2 })
	for _, a := range e.observed().Agents {
		if a.Key == "wsl:1:1" {
			t.Error("the Windows helper reported a WSL process and was believed")
		}
	}
	for _, a := range windows() {
		if a.Management != "unmanaged" || a.Activity != nil || a.Workspace != "" {
			t.Errorf("before opting in: %+v", a)
		}
		for _, id := range []string{a.Key, fmt.Sprint(a.PID)} {
			for _, act := range []string{"review", "stop", "interrupt", "continue", "conversation/saving"} {
				if code, _ := e.request("POST", "/sessions/"+id+"/"+act, map[string]any{}, nil); code < 400 {
					t.Errorf("%s on external agent %s returned %d", act, id, code)
				}
			}
		}
	}

	e.post("/preferences", map[string]any{"observe_claude_status": true}, 200, nil)
	e.wait("Claude's own status", func() bool {
		w := windows()
		return len(w) == 2 && w[0].Activity != nil && w[0].Activity.Status == "busy" && w[0].Workspace == `D:\shop` && w[1].Activity == nil
	})
	e.post("/preferences", map[string]any{"observe_claude_status": false}, 200, nil)
	e.wait("status to go away", func() bool { w := windows(); return len(w) == 2 && w[0].Activity == nil && w[0].Workspace == "" })

	if err := e.sup.Close(); err != nil {
		t.Fatal(err)
	}
	asked := func() string { b, _ := os.ReadFile(root + "/asked"); return string(b) }
	e.wait("the helper to end", func() bool { return strings.HasSuffix(asked(), "closed\n") })
	want := `{"claude_status":false}` + "\n" + `{"claude_status":true}` + "\n" + `{"claude_status":false}` + "\nclosed\n"
	if asked() != want { // nothing but the one setting is ever sent
		t.Errorf("sent to the helper: %q", asked())
	}
}

// runningClaude starts an agent this supervisor did not start: any program called claude.
func runningClaude(t *testing.T, root string) int {
	t.Helper()
	sleep, err := os.ReadFile("/bin/sleep")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root+"/claude", sleep, 0o700); err != nil {
		t.Fatal(err)
	}
	// The shell ends at once, so the agent is nobody's child here. This program's own children are hidden.
	out, err := exec.Command("sh", "-c", `cd "$1/repo" && { setsid "$1/claude" 60 >/dev/null 2>&1 & echo $!; }`, "sh", root).Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

func TestSlowClaudeDoesNotHoldUpScans(t *testing.T) {
	t.Parallel()
	root := newRoot(t, "20ms")
	pid := runningClaude(t, root)
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = agents ]; then sleep 2; echo '[{\"pid\":%d,\"cwd\":\"/x\",\"status\":\"waiting\",\"waitingFor\":\"input needed\"}]'; else echo 2.1.331; fi\n", pid)
	if err := os.WriteFile(root+"/bin/claude", []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(root)
	cfg.Discover = true
	e := open(t, cfg, root)
	mine := func() *supervisor.ObservedAgent {
		for _, a := range e.observed().Agents {
			if a.Host == "wsl" && a.PID == pid {
				return &a
			}
		}
		return nil
	}
	e.wait("the agent", func() bool { e.sup.Rescan(); return mine() != nil })
	if a := mine(); a.Workspace != root+"/repo" || a.Confidence != "low" || a.Activity != nil {
		t.Errorf("%+v", a)
	}
	if err := e.sup.SetClaudeStatus(true); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	for range 3 {
		e.sup.Rescan()
	}
	if took := time.Since(began); took > 1500*time.Millisecond || e.observed().ClaudeAsked {
		t.Errorf("scans waited for Claude Code: %v", took)
	}
	e.wait("the slow answer", func() bool {
		e.sup.Rescan()
		a := mine()
		return a != nil && a.Activity != nil && a.Activity.Status == "waiting" && a.Activity.WaitingFor == "input needed"
	})
	_ = syscall.Kill(pid, syscall.SIGKILL)
	e.wait("the agent to go", func() bool { e.sup.Rescan(); return mine() == nil })
}

func TestLosingWindowsIsShown(t *testing.T) {
	t.Parallel()
	for name, c := range map[string][2]string{
		"ended":         {`printf '%s\n' '` + line(t, observe.Protocol, 41) + `'; sleep 0.3`, "ended"},
		"other version": {`printf '%s\n' '` + line(t, 99, 41) + `'; sleep 5`, "another version"},
		"garbage":       {`echo hello; sleep 5`, "unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, _ := withHelper(t, c[0])
			e.wait("the loss", func() bool { return e.observed().Windows.State == "lost" })
			v := e.observed()
			if !strings.Contains(v.Windows.Reason, c[1]) {
				t.Errorf("reason %q", v.Windows.Reason)
			}
			for _, a := range v.Agents {
				if a.Host == "windows" {
					t.Errorf("still listed: %+v", a)
				}
			}
		})
	}
}

func TestQuotaOnRequest(t *testing.T) {
	t.Parallel()
	e, root := withHelper(t, `if [ "$1" = antigravity-quota ]; then echo '[{"bucket":"Gemini Models","window":"gemini-5h","seconds":18000,"used_percent":91.5,"resets_at":"2099-01-01T00:00:00Z"}]'; else cat > /dev/null; fi`)
	quotas := func(provider string) (out []supervisor.Quota) {
		for _, q := range e.overview().Quotas {
			if q.Provider == provider {
				out = append(out, q)
			}
		}
		return
	}
	e.post("/quotas/claude-code/read", nil, 400, nil)
	e.post("/quotas/other/read", nil, 400, nil)
	e.post("/quotas/antigravity/read", nil, 200, nil)
	e.post("/quotas/antigravity/read", nil, 409, nil) // straight after
	if q := quotas("antigravity"); len(q) != 1 || *q[0].UsedPercent != 91.5 || q[0].Source != "agy_usage" || q[0].Bucket != "Gemini Models" {
		t.Errorf("%+v", q)
	}
	warned := false
	for _, a := range e.overview().Attention {
		warned = warned || a.Provider == "antigravity" && a.Detail == "Gemini Models, 5-hour"
	}
	if !warned {
		t.Error("no warning at 91.5%")
	}

	e.post("/quotas/codex/read", nil, 200, nil)
	alone := quotas("codex")
	if len(alone) != 2 {
		t.Fatalf("codex: %+v", alone)
	}
	if threads, _ := filepath.Glob(root + "/codex-home/*thread*"); len(threads) != 0 {
		t.Errorf("reading quota opened a thread: %v", threads)
	}
	if n := len(e.overview().Sessions); n != 0 {
		t.Errorf("reading quota created %d sessions", n)
	}
	// Two sessions on the same account report the same two windows, not four more.
	for range 2 {
		e.waitState(e.start("codex", "hello"), "awaiting_input")
	}
	if q := quotas("codex"); len(q) != 2 || q[0].Account != alone[0].Account {
		t.Errorf("one account counted more than once: %+v", q)
	}
	var h []struct {
		Provider, Account, Window string
		UsedPercent               float64 `json:"used_percent"`
	}
	if code, b := e.request("GET", "/quotas/history", nil, &h); code != 200 {
		t.Fatalf("%d %s", code, b)
	}
	windows := map[string]bool{}
	for _, p := range h {
		windows[p.Provider+p.Account+p.Window] = true
	}
	if len(windows) != 3 || len(h) > 6 { // a quarter-hour boundary can fall inside the test
		t.Errorf("history: %+v", h)
	}
}
