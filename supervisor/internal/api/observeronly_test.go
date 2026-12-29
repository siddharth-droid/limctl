//go:build linux

package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-supervisor/internal/claudelimits"
	"agent-supervisor/internal/conversation"
	"agent-supervisor/internal/store"
	"agent-supervisor/internal/supervisor"
)

// observing opens an observer on the state that a full supervisor left behind.
func observing(t *testing.T, change func(*supervisor.Config)) *env {
	root := newRoot(t, "20ms")
	cfg := testConfig(root)
	full := open(t, cfg, root)
	id := full.start("codex", "look")
	full.waitState(id, "awaiting_input")
	full.endProcess(id)
	full.close()
	_ = os.WriteFile(root+"/earlier", []byte(id), 0o600)
	cfg.ObserverOnly = true
	if change != nil {
		change(&cfg)
	}
	return open(t, cfg, root)
}

func TestObserverCannotControlAnything(t *testing.T) {
	t.Parallel()
	e := observing(t, nil)
	b, _ := os.ReadFile(e.root + "/earlier")
	id := string(b)

	// Every route that exists, read from the source, so that a new one is refused until someone decides.
	src, err := os.ReadFile("api.go")
	if err != nil {
		t.Fatal(err)
	}
	routes := regexp.MustCompile(`authed\("(GET|POST) (/api/v1[^"]*)"`).FindAllStringSubmatch(string(src), -1)
	if len(routes) < 20 {
		t.Fatalf("only %d routes found", len(routes))
	}
	allowed := 0
	for _, r := range routes {
		if observerRoutes[r[1]+" "+r[2]] {
			allowed++
			continue
		}
		path := strings.NewReplacer("/api/v1", "", "{id}", id).Replace(r[2])
		body := map[string]any{"provider": "claude-code", "workspace": e.root + "/repo", "prompt": "x", "decision": "decline", "digest": "x", "id": "x", "save": true}
		if code, got := e.request(r[1], path, body, nil); code != http.StatusForbidden || !strings.Contains(got, "observer_only") {
			t.Errorf("%s %s: %d %s", r[1], path, code, got)
		}
	}
	if allowed != len(observerRoutes) {
		t.Errorf("%d of %d allowed routes exist", allowed, len(observerRoutes))
	}

	// The supervisor refuses by itself, without the API in front of it.
	_, start := e.sup.Start(supervisor.StartRequest{Provider: supervisor.Claude, Workspace: e.root + "/repo", Prompt: "x"})
	_, review := e.sup.ReviewApproval("a", "b")
	for name, err := range map[string]error{"start": start, "continue": e.sup.Continue(id, "x", ""), "interrupt": e.sup.Interrupt(t.Context(), id), "stop": e.sup.Stop(t.Context(), id), "review": review,
		"approve": e.sup.DecideApproval("a", "b", "c", true), "decline": e.sup.DecideApproval("a", "b", "c", false)} {
		if !errors.Is(err, supervisor.ErrObserverOnly) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(e.sup.Runtimes()) != 0 {
		t.Error("it has a runtime to start agents with")
	}
	if left, _ := filepath.Glob(e.root + "/state/run/*.sock"); len(left) != 0 {
		t.Errorf("it listens for agents: %v", left)
	}
	if n := len(e.overview().Sessions); n != 0 {
		t.Errorf("%d sessions are shown", n)
	}
	e.post("/preferences", map[string]any{"save_conversations": true}, 403, nil)
	e.post("/preferences", map[string]any{"observe_claude_status": false}, 200, nil)
}

func TestObserverNeedsNothingElse(t *testing.T) {
	t.Parallel()
	e := observing(t, func(c *supervisor.Config) {
		c.ClaudeBin, c.CodexBin, c.Bwrap, c.WindowsHelper, c.Discover = c.StateDir+"/no", c.StateDir+"/no", c.StateDir+"/no", "", true
	})
	var o struct {
		ObserverOnly bool `json:"observer_only"`
		Setup        supervisor.Setup
		Providers    []supervisor.Provider
		External     supervisor.Observation
	}
	e.wait("the first scan", func() bool { e.request("GET", "/overview", nil, &o); return o.External.WSL.State == "live" })
	if !o.ObserverOnly || o.Setup.WindowsHelper || o.External.Windows.State != "off" || o.External.Windows.Reason == "" {
		t.Errorf("%+v", o)
	}
	for _, p := range o.Providers {
		if p.Available || p.Problem == "" {
			t.Errorf("%s: %+v", p.ID, p)
		}
	}
	for _, p := range []string{"codex", "antigravity"} {
		if code, b := e.request("POST", "/quotas/"+p+"/read", nil, nil); code != 409 || len(b) < 40 {
			t.Errorf("%s: %d %s", p, code, b)
		}
	}
}

func TestObserverShowsLimitsFromTheStatusLine(t *testing.T) {
	e := observing(t, nil)
	in, err := supervisor.LimitsInstall(e.root+"/state", e.root+"/bin/limctl")
	if err != nil {
		t.Fatal(err)
	}
	claude := func() (out []supervisor.Quota) {
		for _, q := range e.overview().Quotas {
			if q.Provider == supervisor.Claude {
				out = append(out, q)
			}
		}
		return
	}
	if q := claude(); len(q) != 0 {
		t.Fatalf("before any reading: %+v", q)
	}
	now := time.Now().Unix()
	ms := time.Now().UnixMilli()
	put := func(five, seven *claudelimits.Window) {
		r := claudelimits.Reading{Version: 3, Limits: map[string]claudelimits.Window{}}
		if five != nil {
			r.Limits["five_hour"] = *five
		}
		if seven != nil {
			r.Limits["seven_day"] = *seven
		}
		b, _ := json.Marshal(r)
		_ = os.WriteFile(in.Limits, b, 0o600)
		e.sup.Rescan()
		e.sup.Rescan()
	}
	put(&claudelimits.Window{Used: 23.5, ResetsAt: now + 3600, ReceivedAt: ms - 7200_000}, nil)
	q := claude()
	if len(q) != 1 || *q[0].UsedPercent != 23.5 || q[0].Window != "five_hour" || !q[0].Stale || q[0].Source != "claude_status_line_wsl" || *q[0].DurationSeconds != 18000 {
		t.Fatalf("a stale reading of one limit: %+v", q)
	}
	put(&claudelimits.Window{Used: 24, ResetsAt: now + 3600, ReceivedAt: ms}, &claudelimits.Window{Used: 0, ResetsAt: now + 9e4, ReceivedAt: ms})
	if q = claude(); len(q) != 2 || q[0].Stale || *q[0].UsedPercent != 24 || *q[1].UsedPercent != 0 {
		t.Fatalf("both limits: %+v", q)
	}
	low := 2.0
	put(&claudelimits.Window{Used: 85, ResetsAt: now + 3600, ReceivedAt: ms + 1, Lower: &low}, nil) // it cannot be told which is newer
	if q = claude(); q[0].Lower == nil || *q[0].Lower != 2 {
		t.Errorf("an uncertain value is shown as certain: %+v", q[0])
	}
	for _, a := range e.overview().Attention {
		if a.Provider == supervisor.Claude {
			t.Errorf("an uncertain value raised a warning: %+v", a)
		}
	}
	put(&claudelimits.Window{Used: 24, ResetsAt: now + 3600, ReceivedAt: ms + 2}, nil)
	if q = claude(); q[0].Lower != nil {
		t.Errorf("still uncertain: %+v", q[0])
	}
	_ = os.WriteFile(in.Limits, []byte("{damaged"), 0o600)
	e.sup.Rescan()
	if q = claude(); len(q) != 2 || *q[0].UsedPercent != 24 {
		t.Errorf("after damage: %+v", q)
	}
	put(&claudelimits.Window{Used: 99, ResetsAt: now + 3600, ReceivedAt: ms + 1e9}, nil) // from a wrong clock
	if q = claude(); *q[0].UsedPercent != 24 {
		t.Errorf("a reading from the future: %+v", q)
	}
	var points []store.QuotaPoint
	e.request("GET", "/quotas/history", nil, &points)
	points = slices.DeleteFunc(points, func(p store.QuotaPoint) bool { return p.Provider != supervisor.Claude })
	if len(points) > 3 {
		t.Errorf("the same reading was stored again: %d points", len(points))
	}
}

// What someone sees who presses "Read now" for Codex, for every state its installation here can be in.
func TestCodexLimitsBySetup(t *testing.T) {
	t.Parallel()
	answer := func(account string) string {
		return `#!/bin/sh
[ "$1" = --version ] && { echo "codex-cli 0.177.3"; exit; }
while read -r l; do case "$l" in
*'"id":1,'*) echo '{"id":1,"result":{}}' ;;
*'"id":2,'*) echo '{"id":2,"result":` + account + `}' ;;
*'"id":3,'*) echo '{"id":3,"result":{"rateLimits":{"limitId":"codex","primary":{"usedPercent":41,"windowDurationMins":300,"resetsAt":4102444800}}}}' ;;
esac; done
`
	}
	for name, c := range map[string]struct {
		script    string
		available bool
		broken    bool
		code      int
		says      string
	}{
		"signed in":                {answer(`{"account":{"type":"chatgpt","planType":"plus"}}`), true, false, 200, ""},
		"not signed in":            {answer(`{"account":null,"requiresOpenaiAuth":true}`), true, false, 409, "codex login"},
		"workplace":                {answer(`{"account":{"type":"chatgpt","planType":"business"}}`), true, false, 409, "workplace"},
		"business by another name": {answer(`{"account":{"type":"chatgpt","planType":"self_serve_business_usage_based"}}`), true, false, 409, "workplace"},
		"too old":                  {strings.Replace(answer(`{}`), `{"id":1,"result":{}}`, `{"id":1,"error":{"code":-32600,"message":"Invalid request: unknown variant"}}`, 1), true, false, 409, "update Codex"},
		"does not start":           {"#!/bin/sh\nexit 127\n", false, true, 409, "not available"},
	} {
		root := newRoot(t, "20ms")
		cfg := testConfig(root)
		cfg.ObserverOnly, cfg.CodexBin = true, root+"/bin/own-codex"
		_ = os.WriteFile(cfg.CodexBin, []byte(c.script), 0o700)
		e := open(t, cfg, root)
		var p supervisor.Provider
		for _, x := range e.sup.Providers() {
			if x.ID == supervisor.Codex {
				p = x
			}
		}
		code, b := e.request("POST", "/quotas/codex/read", nil, nil)
		n := len(e.overview().Quotas)
		if p.Available != c.available || p.Broken != c.broken || code != c.code || !strings.Contains(b, c.says) || (n == 1) != (code == 200) {
			t.Errorf("%s: available %v, broken %v, %d %s, %d limits", name, p.Available, p.Broken, code, b, n)
		}
	}
}

// WSL and Windows are kept apart, a jump is told, and clearing forgets both and nothing else.
func TestClaudeReadingsOfTwoPlaces(t *testing.T) {
	root := newRoot(t, "20ms")
	cfg := testConfig(root)
	cfg.ObserverOnly, cfg.Discover, cfg.WindowsHelper = true, true, root+"/bin/helper"
	now := time.Now()
	put := func(path string, five float64, reset int64, jumped int64) {
		at := time.Now().UnixMilli()
		b, _ := json.Marshal(claudelimits.Reading{Version: 3, JumpedAt: jumped, Limits: map[string]claudelimits.Window{"five_hour": {Used: five, ResetsAt: now.Unix() + reset, ReceivedAt: at}, "seven_day": {Used: 50, ResetsAt: now.Unix() + 9e4, ReceivedAt: at}}})
		_ = os.WriteFile(path+".tmp", b, 0o600)
		_ = os.Rename(path+".tmp", path)
	}
	// Stands in for the Windows helper: it reports a file, and clears it on request.
	win := root + "/win.json"
	_ = os.WriteFile(cfg.WindowsHelper, []byte(fmt.Sprintf(`#!/bin/sh
if [ "$1" = claude-limits ]; then echo "$2" >> %s/asked; echo "{\"version\":3,\"limits\":{},\"cleared_at\":$(date +%%s%%3N)}" > %s; exit; fi
while :; do echo "{\"protocol\":2,\"agents\":[],\"limits_on\":true,\"limits\":$(cat %s)}"; sleep 0.2; done
`, root, win, win)), 0o700)
	put(win, 70, 3000, 0)
	e := open(t, cfg, root)
	in, _ := supervisor.LimitsInstall(root+"/state", root+"/bin/limctl")
	put(in.Limits, 20, 9000, 0)
	e.sup.Rescan()
	read := func() string {
		var out []string
		for _, q := range e.overview().Quotas {
			if q.Provider == supervisor.Claude {
				out = append(out, fmt.Sprintf("%s %s %v", strings.TrimPrefix(q.Source, "claude_status_line_"), q.Window, *q.UsedPercent))
			}
		}
		slices.Sort(out)
		return strings.Join(out, ", ")
	}
	want := "windows five_hour 70, windows seven_day 50, wsl five_hour 20, wsl seven_day 50"
	e.wait("both places", func() bool { return read() == want })
	jumped := func() bool {
		var o struct{ Setup supervisor.Setup }
		e.request("GET", "/overview", nil, &o)
		return o.Setup.ClaudeLimits["wsl"].JumpedAt != nil && o.Setup.ClaudeLimits["windows"].JumpedAt == nil
	}
	if jumped() {
		t.Error("a jump was reported too early")
	}
	put(in.Limits, 5, 12000, time.Now().UnixMilli())
	e.sup.Rescan()
	if got := read(); got != strings.Replace(want, "wsl five_hour 20", "wsl five_hour 5", 1) || !jumped() {
		t.Errorf("after a jump: %s, told %v", got, jumped())
	}

	before, _ := os.ReadFile(in.Settings)
	e.post("/claude-readings/clear", nil, 200, nil)
	time.Sleep(600 * time.Millisecond) // the helper goes on reporting
	e.sup.Rescan()
	asked, _ := os.ReadFile(root + "/asked")
	after, _ := os.ReadFile(in.Settings)
	if got := read(); got != "" || jumped() || string(asked) != "clear\n" || string(before) != string(after) {
		t.Errorf("after clearing: %q, told %v, helper asked %q", got, jumped(), asked)
	}
	put(in.Limits, 6, 12000, 0)
	e.sup.Rescan()
	if got := read(); got != "wsl five_hour 6, wsl seven_day 50" {
		t.Errorf("the next reading: %s", got)
	}
}

// The time a command ran must not contain the time a person took to approve it.
func TestApprovalWaitIsNotRunTime(t *testing.T) {
	t.Parallel()
	e := isolated(t, nil)
	check := func(id string, ran bool) {
		t.Helper()
		x := e.detail(id).lastTool()
		if x.WaitMS == nil || *x.WaitMS < 1400 || x.CombinedMS != nil || ran && (x.DurationMS == nil || *x.DurationMS > 1300) || !ran && x.DurationMS != nil {
			show := func(p *int64) string {
				if p == nil {
					return "none"
				}
				return fmt.Sprint(*p)
			}
			t.Errorf("ran %v: waited %s, ran %s, combined %s", ran, show(x.WaitMS), show(x.DurationMS), show(x.CombinedMS))
		}
	}
	for _, decision := range []string{"approve_once", "decline"} {
		id, p := e.command("true")
		time.Sleep(1500 * time.Millisecond)
		e.decide(p, decision, 200)
		e.waitState(id, "completed")
		check(id, decision == "approve_once")
	}
	id := e.startAs("claude-code", "command", "unrestricted_commands")
	p := e.approval(id)
	time.Sleep(1500 * time.Millisecond)
	e.decide(p, "approve_once", 200)
	e.waitState(id, "completed")
	check(id, true)
}

func TestClaudesOwnEditsWarn(t *testing.T) {
	t.Parallel()
	e := start(t, "20ms")
	id := e.startAs("claude-code", "makefile", "workspace_write")
	e.waitState(id, "completed")
	notes := 0
	for _, i := range e.conversation(id).Items {
		if i.Kind == conversation.ToolCall && len(i.Tool.Notes) > 0 {
			notes++
			if i.Tool.Notes[0].Kind != "runs_later" || strings.Join(i.Tool.Notes[0].Paths, " ") != "web/Makefile" {
				t.Errorf("%+v", i.Tool.Notes)
			}
		}
	}
	items := 0
	for _, a := range e.overview().Attention {
		if a.Kind == "files" && a.SessionID == id {
			items++
		}
	}
	if notes != 1 || items != 1 {
		t.Errorf("%d notes, %d items", notes, items)
	}
}

// TestRealClaudeReportsLimits runs the real Claude Code in a terminal of its own, with a scripted model and
// limits, through the setting that `limctl claude-limits on` writes.
func TestRealClaudeReportsLimits(t *testing.T) {
	bin := os.Getenv("AGSUP_CLAUDE")
	tmux, err := exec.LookPath("tmux")
	if bin == "" || err != nil {
		t.Skip("AGSUP_CLAUDE is not set or tmux is missing: the status line is NOT verified with the real Claude Code by this run")
	}
	for _, own := range []string{"", "cat > OUT; echo MY-OWN-LINE"} {
		t.Run(own, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			home, project := root+"/home", root+"/project"
			_ = os.MkdirAll(home+"/.claude", 0o700)
			_ = os.MkdirAll(project, 0o700)
			_ = exec.Command("git", "init", "-q", project).Run()
			self, _ := os.Executable()
			_ = os.WriteFile(root+"/limctl", []byte("#!/bin/sh\nTEST_ROLE=statusline exec '"+self+"' \"$@\"\n"), 0o700)
			in := claudelimits.Install{Settings: home + "/.claude/settings.json", Program: root + "/limctl", Limits: root + "/limits.json", Record: root + "/record.json", Shell: true}
			if own != "" {
				b, _ := json.Marshal(map[string]any{"statusLine": map[string]any{"type": "command", "command": strings.Replace(own, "OUT", root+"/own.json", 1)}})
				_ = os.WriteFile(in.Settings, b, 0o600)
			}
			p, err := in.On()
			if err == nil {
				err = in.Apply(p)
			}
			if err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(home+"/.claude.json", []byte(fmt.Sprintf(`{"hasCompletedOnboarding":true,"theme":"dark","projects":{%q:{"hasTrustDialogAccepted":true,"hasCompletedProjectOnboarding":true}}}`, project)), 0o600)
			reset := time.Now().Unix() + 7200
			m := &model{results: map[string]string{}, header: map[string]string{"anthropic-ratelimit-unified-status": "allowed", "anthropic-ratelimit-unified-representative-claim": "five_hour", "anthropic-ratelimit-unified-reset": fmt.Sprint(reset),
				"anthropic-ratelimit-unified-5h-status": "allowed", "anthropic-ratelimit-unified-5h-utilization": "0.235", "anthropic-ratelimit-unified-5h-reset": fmt.Sprint(reset),
				"anthropic-ratelimit-unified-7d-status": "allowed", "anthropic-ratelimit-unified-7d-utilization": "0.41", "anthropic-ratelimit-unified-7d-reset": fmt.Sprint(reset + 86400)}}
			srv := serveModel(t, m)
			tm := func(args ...string) string {
				c := exec.Command(tmux, append([]string{"-S", root + "/tmux"}, args...)...)
				b, _ := c.CombinedOutput()
				return string(b)
			}
			tm("new-session", "-d", "-x", "120", "-y", "30", "-s", "a", "-c", project, "env", "-i", "HOME="+home, "PATH=/usr/bin:/bin", "TERM=xterm-256color", "LANG=C.UTF-8", "ANTHROPIC_BASE_URL="+srv,
				"CLAUDE_CODE_OAUTH_TOKEN=synthetic-not-a-token", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", bin, "hi")
			var r claudelimits.Reading
			for end := time.Now().Add(40 * time.Second); len(r.Limits) == 0 && time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
				r, _ = claudelimits.Load(in.Limits)
			}
			time.Sleep(700 * time.Millisecond)
			screen := tm("capture-pane", "-p", "-t", "a")
			pid, _ := strconv.Atoi(strings.TrimSpace(tm("display-message", "-p", "-t", "a", "#{pane_pid}")))
			tm("kill-server")
			for i := 0; pid > 1 && i < 100 && syscall.Kill(-pid, syscall.SIGKILL) == nil; i++ { // it still writes to its home
				time.Sleep(50 * time.Millisecond)
			}
			if r.Limits["five_hour"].Used != 23.5 || r.Limits["seven_day"].Used != 41 || r.Limits["five_hour"].ResetsAt != reset {
				t.Errorf("own %q: %+v\n%s", own, r, screen)
			}
			if own != "" {
				var d map[string]any
				b, _ := os.ReadFile(root + "/own.json")
				if json.Unmarshal(b, &d) != nil || d["session_id"] == nil || !strings.Contains(screen, "MY-OWN-LINE") {
					t.Errorf("the user's own status line got %.200s and shows\n%s", b, screen)
				}
			}
		})
	}
}

func TestOldCombinedTimesAreNotShownAsRunTime(t *testing.T) {
	t.Parallel()
	root := newRoot(t, "20ms")
	_ = os.MkdirAll(root+"/state", 0o700)
	db, err := store.OpenAt(t.Context(), root+"/state/supervisor.db", 5)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO sessions (session_id, provider, state, task_outcome, management_state, runtime_driver_id, worktree_path, created_at_utc, updated_at_utc) VALUES ('s_old', 'claude-code', 'completed', 'succeeded', 'managed', 'native-agent-sandbox', '/x', '2026-12-23T00:00:00Z', '2026-12-23T00:00:00Z')`,
		`INSERT INTO tool_executions (tool_id, session_id, provider_tool_call_id, tool_name, category, status, duration_ms, channels_seen_json, started_at_utc) VALUES ('t1', 's_old', 'p1', 'mcp__agctl__run', 'shell', 'succeeded', 1033484, '[]', '2026-12-23T00:00:00Z')`,
		`INSERT INTO tool_executions (tool_id, session_id, provider_tool_call_id, tool_name, category, status, duration_ms, channels_seen_json, started_at_utc) VALUES ('t2', 's_old', 'p2', 'Read', 'file_read', 'succeeded', 18, '[]', '2026-12-23T00:00:01Z')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	e := open(t, testConfig(root), root)
	tools := e.detail("s_old").Tools
	if len(tools) != 2 || tools[0].DurationMS != nil || tools[0].CombinedMS == nil || *tools[0].CombinedMS != 1033484 || tools[1].DurationMS == nil || *tools[1].DurationMS != 18 {
		t.Errorf("%+v", tools)
	}
}
