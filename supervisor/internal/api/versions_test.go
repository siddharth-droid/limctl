//go:build linux

package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-supervisor/internal/claudelimits"
	"agent-supervisor/internal/realplaces"
	"agent-supervisor/internal/supervisor"
)

func TestTestsRefuseRealPlaces(t *testing.T) {
	if realplaces.Isolated() != nil {
		t.Fatal("the tests run with real folders")
	}
	for name, helper := range map[string]string{"real": "exit 1", "does not know the question": "echo usage; exit 1", "did not run": "exit 0", "something else": "echo not found"} {
		root := t.TempDir()
		_ = os.WriteFile(root+"/helper", []byte("#!/bin/sh\n[ $1 = check-isolated ] || echo started >> "+root+"/started\n"+helper), 0o700)
		cfg := testConfig(root + "/own")
		cfg.WindowsHelper = root + "/helper"
		done := make(chan bool)
		var inner testing.T // ends itself instead of this test
		go func() { defer close(done); refuseRealPlaces(&inner, cfg, root+"/own") }()
		<-done
		if !inner.Failed() {
			t.Errorf("%s: accepted", name)
		}
		if _, err := os.Stat(root + "/started"); err == nil {
			t.Errorf("%s: it was started all the same", name)
		}
	}
}

// Readings that cannot be read, here and on Windows: earlier numbers stay with their age, and the page is told why.
func TestUnreadableReadingsAreExplained(t *testing.T) {
	root := newRoot(t, "20ms")
	cfg := testConfig(root)
	cfg.ObserverOnly, cfg.Discover, cfg.WindowsHelper = true, true, root+"/bin/helper"
	good := func(used int) string {
		at := time.Now()
		return fmt.Sprintf(`{"version":3,"limits":{"five_hour":{"used_percent":%d,"resets_at":%d,"received_at":%d}}}`, used, at.Unix()+3600, at.UnixMilli())
	}
	_ = os.WriteFile(root+"/line", []byte(`{"protocol":2,"agents":[],"limits_on":true,"limits":`+good(70)+`}`), 0o600)
	_ = os.WriteFile(cfg.WindowsHelper, []byte("#!/bin/sh\nwhile :; do cat "+root+"/line; echo; sleep 0.1; done\n"), 0o700)
	e := open(t, cfg, root)
	in, _ := supervisor.LimitsInstall(root+"/state", root+"/bin/limctl")
	_ = os.WriteFile(in.Limits, []byte(good(20)), 0o600)
	e.sup.Rescan()
	read := func() string {
		out := map[string]string{}
		for _, q := range e.overview().Quotas {
			out[q.Source] = fmt.Sprint(*q.UsedPercent)
		}
		return out["claude_status_line_wsl"] + " " + out["claude_status_line_windows"]
	}
	e.wait("both", func() bool { return read() == "20 70" })
	for stored, want := range map[string]string{`{"version":9,"limits":[]}`: "newer", "{cut": "damaged"} {
		_ = os.WriteFile(in.Limits, []byte(stored), 0o600)
		_ = os.WriteFile(root+"/line.new", []byte(`{"protocol":2,"agents":[],"limits_on":true,"limits_problem":"`+want+`"}`), 0o600)
		_ = os.Rename(root+"/line.new", root+"/line")
		e.wait("the problem", func() bool {
			e.sup.Rescan()
			s := e.sup.Setup().ClaudeLimits
			return s["wsl"].Problem == want && s["windows"].Problem == want
		})
		if got := read(); got != "20 70" {
			t.Errorf("%s: %s", want, got)
		}
		if b, _ := os.ReadFile(in.Limits); string(b) != stored {
			t.Errorf("%s: the file was changed to %s", want, b)
		}
	}
	_ = os.WriteFile(in.Limits, []byte(good(21)), 0o600)
	e.sup.Rescan()
	if s := e.sup.Setup().ClaudeLimits["wsl"]; s.Problem != "" || !strings.HasPrefix(read(), "21 ") {
		t.Errorf("afterwards: %+v %s", s, read())
	}
}

// Claude Code may be renewing its login when limctl stops. It must be asked to end, and get the time for it.
func TestClaudeIsNotCutOff(t *testing.T) {
	t.Parallel()
	root := newRoot(t, "20ms")
	_ = os.WriteFile(root+"/bin/claude", []byte(`#!/bin/sh
[ "$1" = agents ] || { echo 2.1.331; exit; }
trap 'sleep 1; echo renewed > `+root+`/login; exit' TERM
echo > `+root+`/asked
while :; do sleep 0.05; done
`), 0o700)
	runningClaude(t, root) // without one, nobody is asked
	cfg := testConfig(root)
	cfg.Discover = true
	e := open(t, cfg, root)
	if err := e.sup.SetClaudeStatus(true); err != nil {
		t.Fatal(err)
	}
	e.wait("the question", func() bool { e.sup.Rescan(); _, err := os.Stat(root + "/asked"); return err == nil })
	_ = e.sup.Close()
	if b, _ := os.ReadFile(root + "/login"); string(b) != "renewed\n" {
		t.Errorf("Claude Code was cut off: %q", b)
	}
}

// Versions together. AGSUP_OLD_AGCTL is the agctl of 0.4.1-alpha.1; AGSUP_OLD_HELPER and AGSUP_WINDOWS_HELPER are scripts
// that start the old and the new Windows helper in folders of their own.
func oldAgctl(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("AGSUP_OLD_AGCTL")
	if bin == "" {
		t.Skip("AGSUP_OLD_AGCTL is not set: 0.4.1-alpha.1 is NOT verified by this run")
	}
	return bin
}

func statusLine(t *testing.T, program, file string, used float64, worked int) {
	t.Helper()
	n := time.Now().Unix()
	d, _ := json.Marshal(map[string]any{"session_id": "s", "cost": map[string]any{"total_api_duration_ms": worked}, "rate_limits": map[string]any{
		"five_hour": map[string]any{"used_percentage": used, "resets_at": n - n%60 + 3600}, "seven_day": map[string]any{"used_percentage": 40, "resets_at": n - n%60 + 86400}}})
	c := exec.Command(program, "statusline", file)
	c.Stdin = strings.NewReader(string(d))
	if out, err := c.CombinedOutput(); err != nil || len(out) > 0 {
		t.Errorf("Claude Code would see %q, %v", out, err)
	}
}

func TestReadingsOfTheFirstAlpha(t *testing.T) {
	old := oldAgctl(t)
	file := t.TempDir() + "/limits.json"
	used := func() string {
		r, err := claudelimits.Load(file)
		return fmt.Sprint(r.Limits["five_hour"].Used, " ", r.Limits["seven_day"].Used, " ", claudelimits.Problem(err))
	}
	statusLine(t, old, file, 30, 0)
	statusLine(t, old, file, 35, 0)
	if b, _ := os.ReadFile(file); !strings.Contains(string(b), `"version":2`) || used() != "35 40 " {
		t.Fatalf("stored by the old one: %s, read as %s", b, used())
	}
	self, _ := os.Executable()
	own := t.TempDir() + "/limctl"
	_ = os.WriteFile(own, []byte("#!/bin/sh\nTEST_ROLE=statusline exec '"+self+"' \"$@\"\n"), 0o700)
	statusLine(t, own, file, 30, 0) // an idle session repeats an old number
	if used() != "35 40 " {
		t.Errorf("after a repeat: %s", used())
	}
	statusLine(t, own, file, 36, 10)
	if used() != "36 40 " {
		t.Errorf("after a new answer: %s", used())
	}
	// Going back is not supported. It must say so and not invent numbers.
	c := exec.Command(old, "claude-limits", "status")
	state := os.Getenv("XDG_STATE_HOME") + "/agent-supervisor"
	_ = os.MkdirAll(state, 0o700)
	b, _ := os.ReadFile(file)
	_ = os.WriteFile(state+"/claude-limits.json", b, 0o600)
	defer os.Remove(state + "/claude-limits.json")
	out, _ := c.CombinedOutput()
	if !strings.Contains(string(out), "format this version does not know") || strings.Contains(string(out), "%") {
		t.Errorf("the old one says: %s", out)
	}
	statusLine(t, old, file, 37, 20)
}

func TestOldHelperWithNewSupervisor(t *testing.T) {
	oldAgctl(t)
	e := withRealHelper(t, os.Getenv("AGSUP_OLD_HELPER"))
	e.wait("the difference", func() bool { return e.observed().Windows.State == "lost" })
	if r := e.observed().Windows.Reason; !strings.Contains(r, "another version of limctl") || !strings.Contains(r, "same archive") {
		t.Errorf("%q", r)
	}
	if n := len(e.overview().Quotas); n != 0 {
		t.Errorf("%d limits are shown", n)
	}
	if code, _ := e.request("POST", "/quotas/codex/read", nil, nil); code != 409 {
		t.Errorf("reading Codex: %d", code)
	}
}

func withRealHelper(t *testing.T, helper string) *env {
	t.Helper()
	if helper == "" {
		t.Skip("no Windows helper is set: NOT verified by this run")
	}
	root := newRoot(t, "20ms")
	cfg := testConfig(root)
	cfg.ObserverOnly, cfg.Discover, cfg.CodexBin, cfg.WindowsHelper = true, true, root+"/no", helper
	return open(t, cfg, root)
}

func TestNewHelperWithOldSupervisor(t *testing.T) {
	old, helper := oldAgctl(t), os.Getenv("AGSUP_WINDOWS_HELPER")
	root := t.TempDir()
	cfg := testConfig(root)
	cfg.WindowsHelper = helper
	refuseRealPlaces(t, cfg, root)
	c := exec.Command(old, "observe", "--state-dir", root+"/state", "--addr", "127.0.0.1:7793", "--windows-helper", helper)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Process.Signal(syscall.SIGTERM); _ = c.Wait() }()
	var body string
	for end := time.Now().Add(20 * time.Second); !strings.Contains(body, "another version of limctl") && time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		token, _ := os.ReadFile(filepath.Join(root, "state", "api-token"))
		r, _ := http.NewRequest("GET", "http://127.0.0.1:7793/api/v1/overview", nil)
		r.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		if res, err := http.DefaultClient.Do(r); err == nil {
			b, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			body = string(b)
		}
	}
	if !strings.Contains(body, "another version of limctl") {
		t.Errorf("the old supervisor says nothing: %.600s", body)
	}
}
