//go:build linux

package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"agent-supervisor/internal/fakeagent"
	"agent-supervisor/internal/hookcmd"
	"agent-supervisor/internal/mcpcmd"
	"agent-supervisor/internal/realplaces"
	"agent-supervisor/internal/store"
	"agent-supervisor/internal/supervisor"
)

// These tests run the real supervisor, database, adapters, hooks and HTTP API against simulated
// provider processes. The test binary plays every helper role.
func TestMain(m *testing.M) {
	switch os.Getenv("TEST_ROLE") {
	case "codex":
		os.Exit(fakeagent.Codex(os.Args[1:], os.Stdin, os.Stdout))
	case "claude":
		os.Exit(fakeagent.Claude(os.Args[1:], os.Stdout))
	case "statusline":
		claudelimits.Tap(os.Args[2:], os.Stdin, os.Stdout)
		return
	case "agctl":
		if os.Args[1] == "mcp" {
			os.Exit(mcpcmd.Run(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		}
		os.Exit(hookcmd.Run(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	case "serve": // a separate supervisor process that a test can kill
		sup, err := supervisor.Open(testConfig(os.Getenv("TEST_ROOT")))
		if err != nil {
			fmt.Println("error", err)
			os.Exit(1)
		}
		prompt := "slow"
		if p := os.Getenv("TEST_PROMPT"); p != "" {
			prompt = p
		}
		id, err := sup.Start(supervisor.StartRequest{Provider: supervisor.Claude, Workspace: filepath.Join(os.Getenv("TEST_ROOT"), "repo"), Prompt: prompt, Access: os.Getenv("TEST_ACCESS")})
		id2, err2 := sup.Start(supervisor.StartRequest{Provider: supervisor.Codex, Workspace: filepath.Join(os.Getenv("TEST_ROOT"), "repo"), Prompt: "patch"})
		fmt.Println(id, id2, errors.Join(err, err2))
		for os.Getenv("TEST_APPROVE") != "" { // stands in for a person
			for _, a := range sup.Approvals() {
				if c, err := sup.ReviewApproval(a.ID, a.Digest); err == nil && a.Provider == supervisor.Claude {
					_ = sup.DecideApproval(a.ID, a.Digest, c, true)
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		select {}
	}
	os.Exit(realplaces.Tests(m.Run))
}

func testConfig(root string) supervisor.Config {
	bin := filepath.Join(root, "bin")
	return supervisor.Config{StateDir: filepath.Join(root, "state"), AgctlBin: bin + "/agctl", ClaudeBin: bin + "/claude", CodexBin: bin + "/codex",
		CodexHome: filepath.Join(root, "codex-home"), ApprovalTimeout: 20 * time.Second, Bwrap: os.Getenv("AGSUP_BWRAP")}
}

type env struct {
	t     *testing.T
	root  string
	sup   *supervisor.Supervisor
	srv   *Server
	base  string
	token string
}

func newRoot(t *testing.T, step string) string {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{"bin", "codex-home", "repo"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"claude", "codex", "agctl"} {
		script := fmt.Sprintf("#!/bin/sh\nTEST_ROLE=%s FAKE_AGENT_STEP=%s exec '%s' \"$@\"\n", r, step, self)
		if err := os.WriteFile(filepath.Join(root, "bin", r), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	repo := filepath.Join(root, "repo")
	_ = os.WriteFile(repo+"/a.txt", []byte("a\n"), 0o644)
	for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	return root
}

// refuseRealPlaces stops a test before anything starts if it could reach the developer's own agctl, settings or logins.
func refuseRealPlaces(t *testing.T, cfg supervisor.Config, root string) {
	t.Helper()
	err := errors.Join(realplaces.Isolated(), realplaces.Check(map[string]string{"the state directory": cfg.StateDir, "CodexHome": cfg.CodexHome}))
	// A script in the test's own folder stands in for the Windows helper. Any other helper runs on Windows, with the
	// folders of the Windows user unless whoever starts it changes that, so it is asked first.
	if h := cfg.WindowsHelper; h != "" && !strings.HasPrefix(h, root+"/") {
		if out, e := exec.Command(h, "check-isolated").CombinedOutput(); e != nil || strings.TrimSpace(string(out)) != "isolated" {
			err = errors.Join(err, fmt.Errorf("the Windows helper: %v: %s", e, out))
		}
	}
	if err != nil {
		t.Fatalf("this test does not start: %v", err)
	}
}

func open(t *testing.T, cfg supervisor.Config, root string) *env {
	t.Helper()
	refuseRealPlaces(t, cfg, root)
	sup, err := supervisor.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := OpenAuth(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	l, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, root: root, sup: sup, srv: New(sup, auth, l), base: "http://" + l.Addr().String()}
	go func() { _ = e.srv.Serve(l) }()
	t.Cleanup(e.close)

	// Sign in exactly as a browser does.
	cli, err := ReadCLIToken(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	var code struct{ Code string }
	e.token = cli
	e.post("/login-codes", nil, 200, &code)
	var tok struct{ Token string }
	e.token = ""
	e.post("/login", map[string]any{"code": code.Code}, 200, &tok)
	e.token = tok.Token
	return e
}

func (e *env) close() {
	e.srv.Shutdown()
	if err := e.sup.Close(); err != nil {
		e.t.Errorf("close: %v", err)
	}
}

func start(t *testing.T, step string) *env {
	root := newRoot(t, step)
	return open(t, testConfig(root), root)
}

func (e *env) request(method, path string, body any, out any) (int, string) {
	e.t.Helper()
	var rd io.Reader
	if method == "POST" {
		b, _ := json.Marshal(body)
		if body == nil {
			b = []byte("{}")
		}
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.base+"/api/v1"+path, rd)
	if method == "POST" {
		req.Header.Set("Content-Type", "application/json")
	}
	if e.token != "" {
		req.Header.Set("Authorization", "Bearer "+e.token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if out != nil && res.StatusCode == 200 {
		if err := json.Unmarshal(b, out); err != nil {
			e.t.Fatalf("%s: %v: %s", path, err, b)
		}
	}
	return res.StatusCode, string(b)
}

func (e *env) post(path string, body any, want int, out any) {
	e.t.Helper()
	if code, b := e.request("POST", path, body, out); code != want {
		e.t.Fatalf("POST %s: %d, want %d: %s", path, code, want, b)
	}
}

type overview struct {
	Sessions  []sessionView
	Quotas    []supervisor.Quota
	Attention []supervisor.AttentionItem
	Approvals []supervisor.PendingApproval
}

type detail struct {
	Session sessionView
	Turns   []turnView
	Tools   []toolView
	Events  []event
}

func (e *env) overview() (o overview) { e.request("GET", "/overview", nil, &o); return }
func (e *env) detail(id string) (d detail) {
	e.t.Helper()
	if code, b := e.request("GET", "/sessions/"+id, nil, &d); code != 200 {
		e.t.Fatalf("session %s: %d %s", id, code, b)
	}
	return
}

func (e *env) start(provider, prompt string) string {
	e.t.Helper()
	return e.startAs(provider, prompt, "read_only")
}

func (e *env) startAs(provider, prompt, access string) string {
	e.t.Helper()
	var out struct{ ID string }
	e.post("/sessions", map[string]any{"provider": provider, "workspace": e.root + "/repo", "prompt": prompt, "access": access}, 200, &out)
	return out.ID
}

func (e *env) wait(what string, ok func() bool) {
	e.t.Helper()
	for end := time.Now().Add(25 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	o, _ := json.MarshalIndent(e.overview(), "", " ")
	e.t.Fatalf("timed out waiting for %s\n%s", what, o)
}

func (e *env) waitState(id, state string) detail {
	e.t.Helper()
	var d detail
	e.wait(id+" to be "+state, func() bool { d = e.detail(id); return d.Session.State == state })
	return d
}

func (d detail) count(typ string) (n int) {
	for _, ev := range d.Events {
		if ev.Type == typ {
			n++
		}
	}
	return
}

// Cases 1, 2 and 10.
func TestConcurrentSessionsUsageAndNoLeaks(t *testing.T) {
	t.Parallel()
	e := start(t, "60ms")
	cx, cl := e.start("codex", "canary summarise recent work"), e.start("claude-code", "canary look at dates")
	e.wait("both sessions active together", func() bool {
		n := 0
		for _, s := range e.overview().Sessions {
			if s.Live.Kind == supervisor.KindActive && s.Live.PID > 0 {
				n++
			}
		}
		return n == 2
	})
	dx, dl := e.waitState(cx, "awaiting_input"), e.waitState(cl, "completed")

	if len(dx.Tools) != 2 || len(dl.Tools) != 2 {
		t.Fatalf("tools mixed up: codex %+v claude %+v", dx.Tools, dl.Tools)
	}
	for _, tl := range append(dx.Tools, dl.Tools...) {
		if tl.Status != "succeeded" {
			t.Errorf("tool %+v", tl)
		}
	}
	// Codex: latest cumulative total. Claude: the two models of the final result, not its repeated messages.
	if u := dx.Session.Usage; u.Total == nil || *u.Total != 12040 || u.CostUSD != nil || u.CostBasis != "unavailable" {
		t.Errorf("codex usage %+v", u)
	}
	if u := dl.Session.Usage; *u.Output != 680 || *u.Input != 312 || fmt.Sprintf("%.4f", *u.CostUSD) != "0.0720" || u.CostBasis != "list_equivalent" {
		t.Errorf("claude usage %+v", u)
	}
	// A second Codex turn replaces the cumulative total rather than adding to it.
	e.post("/sessions/"+cx+"/continue", map[string]any{"prompt": "again"}, 200, nil)
	e.wait("second turn", func() bool { u := e.detail(cx).Session.Usage; return u.Total != nil && *u.Total == 24120 })

	o := e.overview()
	if len(o.Quotas) != 4 {
		t.Errorf("want 4 quota windows, got %+v", o.Quotas)
	}
	warned := false
	for _, a := range o.Attention {
		warned = warned || a.Kind == "quota" && a.Provider == "claude-code"
	}
	if !warned {
		t.Error("no warning for the 84% weekly window")
	}

	// Nothing the agents said, read or printed, and no credential, may be served or stored.
	e.waitState(cx, "awaiting_input")
	cli, _ := ReadCLIToken(testConfig(e.root).StateDir)
	secrets := []string{fakeagent.Canary, "TRANSCRIPT", fakeagent.Reasoning, cli, e.token, "demo@example.invalid", "demo-account"}
	var served strings.Builder
	for _, p := range []string{"/overview", "/sessions", "/sessions/" + cx, "/sessions/" + cl, "/providers", "/quotas", "/attention", "/approvals", "/external-agents", "/runtimes"} {
		code, b := e.request("GET", p, nil, nil)
		if code != 200 {
			t.Errorf("GET %s: %d", p, code)
		}
		served.WriteString(b)
	}
	for _, s := range secrets {
		if strings.Contains(served.String(), s) {
			t.Errorf("API leaked %.12q", s)
		}
	}
	files, _ := filepath.Glob(testConfig(e.root).StateDir + "/supervisor.db*")
	for _, f := range files {
		b, _ := os.ReadFile(f)
		for _, s := range secrets {
			if bytes.Contains(b, []byte(s)) {
				t.Errorf("%s contains %.12q", filepath.Base(f), s)
			}
		}
	}
	if _, err := os.Stat(e.root + "/repo/.claude"); err == nil {
		t.Error("the workspace's .claude directory was touched")
	}
}

// Cases 3 and 4.
func TestInterruptThenResumeKeepsHistory(t *testing.T) {
	t.Parallel()
	e := start(t, "50ms")
	id := e.start("codex", "slow")
	e.wait("an in-flight tool", func() bool { d := e.detail(id); return len(d.Tools) == 2 && d.Tools[1].Status == "running" })
	e.post("/sessions/"+id+"/continue", map[string]any{"prompt": "x"}, 409, nil) // a turn is running
	e.post("/sessions/"+id+"/interrupt", nil, 200, nil)
	d := e.waitState(id, "interrupted")
	if tl := d.Tools[1]; tl.Status != "unknown" || tl.Provenance != "inferred" || tl.SideEffects != "uncertain" || tl.ExitCode != nil {
		t.Errorf("tool not reconciled: %+v", tl)
	}
	if d.Tools[0].Status != "succeeded" {
		t.Errorf("finished tool changed: %+v", d.Tools[0])
	}
	e.wait("confirmation", func() bool { d = e.detail(id); return d.count("control.confirmed") == 1 })
	if d.count("control.requested") != 1 || d.count("control.acknowledged") != 1 || d.Session.Live.Kind != supervisor.KindActive {
		t.Errorf("interrupting must not end the process: %+v", d.Session.Live)
	}
	e.post("/sessions/"+id+"/interrupt", nil, 409, nil)

	// End the process, then resume in a new one.
	e.post("/sessions/"+id+"/stop", nil, 200, nil)
	e.wait("resumable", func() bool { return e.detail(id).Session.Live.Kind == supervisor.KindResumable })
	e.post("/sessions/"+id+"/continue", map[string]any{"prompt": "carry on"}, 200, nil)
	d = e.waitState(id, "awaiting_input")
	if d.Session.Runs != 2 || len(d.Turns) != 2 || len(d.Tools) != 4 || d.Turns[0].Outcome != "interrupted" || d.Turns[1].Outcome != "completed" {
		t.Errorf("history lost: runs=%d turns=%+v tools=%d", d.Session.Runs, d.Turns, len(d.Tools))
	}
	if n := len(e.overview().Sessions); n != 1 {
		t.Errorf("resume created another session: %d", n)
	}

	// Claude: a finished session resumes under the same record too.
	c := e.start("claude-code", "look")
	e.waitState(c, "completed")
	e.wait("claude resumable", func() bool { return e.detail(c).Session.Live.Kind == supervisor.KindResumable })
	if e.detail(c).Session.Live.Interrupt.Allowed {
		t.Error("claude must not offer interrupt")
	}
	e.post("/sessions/"+c+"/continue", map[string]any{"prompt": "more"}, 200, nil)
	e.wait("second claude run", func() bool { d = e.detail(c); return d.Session.State == "completed" && d.Session.Runs == 2 })
	if len(d.Tools) != 4 || len(d.Turns) != 2 {
		t.Errorf("claude history: %d tools %d turns", len(d.Tools), len(d.Turns))
	}
}

// Case 5.
func TestApprovalsAreDecidedOnce(t *testing.T) {
	t.Parallel()
	e := start(t, "20ms")
	pending := func(id string) supervisor.PendingApproval {
		var p supervisor.PendingApproval
		e.wait("approval", func() bool {
			for _, a := range e.overview().Approvals {
				if a.SessionID == id {
					p = a
					return true
				}
			}
			return false
		})
		return p
	}
	last := func(d detail) toolView { return d.Tools[len(d.Tools)-1] }

	yes := e.start("codex", "patch")
	p := pending(yes)
	if len(p.Scope.Changes) != 1 || p.Scope.Changes[0].Path != e.root+"/repo/src/date.js" {
		t.Errorf("scope %+v", p.Scope)
	}
	if s := e.detail(yes).Session.State; s != "awaiting_approval" {
		t.Errorf("state %s", s)
	}
	path := "/approvals/" + p.ID
	e.post(path, map[string]any{"digest": strings.Repeat("0", 64), "decision": "approve_once"}, 409, nil)
	e.post(path, map[string]any{"digest": p.Digest, "decision": "approve_for_session"}, 400, nil)
	e.post(path, map[string]any{"digest": p.Digest, "decision": "approve_once"}, 409, nil) // not reviewed
	e.post(path+"/review", map[string]any{"digest": strings.Repeat("0", 64)}, 409, nil)
	var stale, review struct{ Confirm string }
	e.post(path+"/review", map[string]any{"digest": p.Digest}, 200, &stale)
	e.post(path+"/review", map[string]any{"digest": p.Digest}, 200, &review)
	e.post(path, map[string]any{"digest": p.Digest, "decision": "approve_once", "confirm": stale.Confirm}, 409, nil)
	codes := make(chan int, 8)
	for range 8 { // eight simultaneous clicks
		go func() {
			c, _ := e.request("POST", path, map[string]any{"digest": p.Digest, "decision": "approve_once", "confirm": review.Confirm}, nil)
			codes <- c
		}()
	}
	ok := 0
	for range 8 {
		if <-codes == 200 {
			ok++
		}
	}
	if ok != 1 {
		t.Errorf("%d decisions accepted", ok)
	}
	d := e.waitState(yes, "awaiting_input")
	if last(d).Status != "succeeded" || d.count("approval.decided") != 1 {
		t.Errorf("approved change: %+v", last(d))
	}
	for _, ev := range d.Events {
		if strings.HasPrefix(ev.Type, "approval.") && strings.Contains(string(ev.Payload), "date.js") {
			t.Errorf("approval event stores the change: %s", ev.Payload)
		}
	}

	no := e.start("codex", "patch")
	p = pending(no)
	if len(p.Scope.Changes) != 1 || p.Scope.Changes[0].Path != e.root+"/repo/src/date.js" || !strings.Contains(p.Scope.Changes[0].Diff, "getUTCDay") {
		t.Errorf("patch scope %+v", p.Scope)
	}
	e.post("/approvals/"+p.ID, map[string]any{"digest": p.Digest, "decision": "decline"}, 200, nil)
	if d := e.waitState(no, "awaiting_input"); last(d).Status != "denied" || last(d).Summary != "date.js" {
		t.Errorf("declined patch: %+v", last(d))
	}

	// Requests that cannot be shown faithfully, or are unknown, never reach a person.
	for prompt, reason := range map[string]string{"hidden": "scope_not_representable", "unknown request": "unknown_request_type"} {
		id := e.start("codex", prompt)
		d := e.waitState(id, "awaiting_input")
		found := false
		for _, ev := range d.Events {
			found = found || ev.Type == "approval.decided" && strings.Contains(string(ev.Payload), reason)
		}
		if !found {
			t.Errorf("%s: no %s decision", prompt, reason)
		}
	}

	// Interrupting withdraws the request.
	id := e.start("codex", "patch")
	p = pending(id)
	e.post("/sessions/"+id+"/interrupt", nil, 200, nil)
	e.waitState(id, "interrupted")
	e.post("/approvals/"+p.ID, map[string]any{"digest": p.Digest, "decision": "approve_once"}, 409, nil)
}

func TestApprovalExpires(t *testing.T) {
	t.Parallel()
	root := newRoot(t, "20ms")
	cfg := testConfig(root)
	cfg.ApprovalTimeout = 300 * time.Millisecond
	e := open(t, cfg, root)
	d := e.waitState(e.start("codex", "patch"), "awaiting_input")
	if tl := d.Tools[len(d.Tools)-1]; tl.Status != "denied" || len(e.overview().Approvals) != 0 {
		t.Errorf("expired approval: %+v", tl)
	}
}

// Case 6.
func TestRepeatedFailureRaisesOneLoopAlert(t *testing.T) {
	t.Parallel()
	e := start(t, "80ms")
	ids := []string{e.start("codex", "loop"), ""}
	ended := make(chan struct{})
	defer close(ended)
	go func() { // a person approving each of Claude's commands
		for {
			select {
			case <-ended:
				return
			default:
			}
			for _, a := range e.sup.Approvals() {
				if c, err := e.sup.ReviewApproval(a.ID, a.Digest); err == nil {
					_ = e.sup.DecideApproval(a.ID, a.Digest, c, true)
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	loops := func() map[string]supervisor.AttentionItem {
		out := map[string]supervisor.AttentionItem{}
		n := 0
		for _, a := range e.overview().Attention {
			if a.Kind == "loop" {
				out[a.SessionID] = a
				n++
			}
		}
		if n != len(out) {
			t.Errorf("%d loop items for %d sessions", n, len(out))
		}
		return out
	}
	d := e.waitState(ids[0], "awaiting_input")
	if len(d.Tools) != 5 || d.count("control.requested") != 0 {
		t.Error("detection must only alert, never intervene")
	}
	e.wait("final count", func() bool { return strings.Contains(loops()[ids[0]].Title, "5 times") })
	// Separately, because an approved command that changes files would rightly reset the other streak.
	ids[1] = e.startAs("claude-code", "loop", "unrestricted_commands")
	e.waitState(ids[1], "completed")
	e.wait("both alerts", func() bool { return len(loops()) == 2 })
	e.post("/attention/dismiss", map[string]any{"id": loops()[ids[0]].ID}, 200, nil)
	if _, still := loops()[ids[0]]; still {
		t.Error("dismissed alert still shown")
	}
}

// Cases 7 and 8.
func TestSupervisorKilledAndRestarted(t *testing.T) {
	t.Parallel()
	root := newRoot(t, "50ms")
	self, _ := os.Executable()
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), "TEST_ROLE=serve", "TEST_ROOT="+root)
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	var claudeID, codexID string
	if _, err := fmt.Sscan(line, &claudeID, &codexID); err != nil || !strings.HasPrefix(claudeID, "s_") {
		t.Fatalf("serve: %q", line)
	}
	if _, err := supervisor.Open(testConfig(root)); !errors.Is(err, supervisor.ErrAlreadyRunning) {
		t.Fatalf("second supervisor on the same state: %v", err)
	}
	// Read the other supervisor's database until Claude is mid-tool and Codex waits for approval.
	db, err := store.Open(context.Background(), testConfig(root).StateDir+"/supervisor.db")
	if err != nil {
		t.Fatal(err)
	}
	ready := func() bool {
		tools, _ := db.ListToolExecutions(context.Background(), claudeID)
		asked, _ := db.ListUndecidedApprovals(context.Background())
		return len(tools) == 2 && tools[1].Status == "running" && len(asked) == 1
	}
	for end := time.Now().Add(20 * time.Second); !ready(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("agents did not get to work")
		}
	}
	_ = db.Close()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	e := open(t, testConfig(root), root)
	d := e.detail(claudeID)
	if d.Session.State != "detached" || d.Session.Live.Kind != supervisor.KindDetached || d.Session.Live.PID == 0 {
		t.Fatalf("surviving process: %+v", d.Session)
	}
	if l := d.Session.Live; l.Stop.Allowed || l.Interrupt.Allowed || l.Continue.Allowed {
		t.Errorf("detached session offers controls: %+v", l)
	}
	for _, a := range []string{"stop", "interrupt"} {
		e.post("/sessions/"+claudeID+"/"+a, nil, 409, nil)
	}
	e.post("/sessions/"+claudeID+"/continue", map[string]any{"prompt": "x"}, 409, nil)

	x := e.detail(codexID)
	if x.Session.State != "unknown" || x.Session.Outcome != "uncertain" || x.Session.Live.Kind != supervisor.KindResumable {
		t.Errorf("vanished process: %+v", x.Session)
	}
	if len(e.overview().Approvals) != 0 || x.count("approval.requested") != 1 || x.count("approval.decided") != 1 {
		t.Errorf("old approval request survived the restart")
	}
	if len(x.Turns) != 1 || x.Turns[0].Outcome != "uncertain" {
		t.Errorf("turns replayed or misreported: %+v", x.Turns)
	}
	if n := len(e.overview().Sessions); n != 2 {
		t.Errorf("%d sessions after restart", n)
	}

	// When the surviving process ends, its session becomes resumable.
	if err := syscall.Kill(-d.Session.Live.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	e.wait("detached process noticed gone", func() bool {
		e.sup.Rescan()
		s := e.detail(claudeID).Session
		return s.State == "unknown" && s.Live.Kind == supervisor.KindResumable
	})
	// It can be resumed, lost and recovered again.
	e.post("/sessions/"+claudeID+"/continue", map[string]any{"prompt": "look"}, 200, nil)
	if d := e.waitState(claudeID, "completed"); d.Session.Runs != 2 {
		t.Errorf("runs %d", d.Session.Runs)
	}
}

func TestStopCrashAndShutdown(t *testing.T) {
	t.Parallel()
	root := newRoot(t, "50ms")
	e := open(t, testConfig(root), root)
	stop, crash, left := e.start("claude-code", "slow"), e.start("codex", "crash"), e.start("codex", "slow")
	e.wait("running tools", func() bool { return len(e.detail(stop).Tools) == 2 && len(e.detail(left).Tools) == 2 })
	e.post("/sessions/"+stop+"/stop", nil, 200, nil)
	d := e.waitState(stop, "cancelled")
	if tl := d.Tools[1]; d.Session.Outcome != "uncertain" || tl.Status != "unknown" || tl.SideEffects != "uncertain" {
		t.Errorf("stopped mid-task: %+v %+v", d.Session, tl)
	}
	e.wait("stop confirmed", func() bool { c := e.detail(stop).Session.Control; return c != nil && c.Confirmed != nil })
	if d := e.waitState(crash, "failed"); d.Session.ExitCode == nil || *d.Session.ExitCode != 3 {
		t.Errorf("crash: %+v", d.Session)
	}
	pid := e.detail(left).Session.Live.PID
	e.close()
	if err := syscall.Kill(pid, 0); err == nil {
		t.Error("an owned process outlived the supervisor")
	}
	e2 := open(t, testConfig(root), root)
	if d := e2.detail(left); d.Session.State != "cancelled" || d.Session.Live.Kind != supervisor.KindResumable {
		t.Errorf("after a clean shutdown: %+v", d.Session)
	}
}

// Case 9.
func TestRequestsMustBeAuthenticatedAndSameOrigin(t *testing.T) {
	t.Parallel()
	e := start(t, "20ms")
	do := func(method, path, token string, h map[string]string) int {
		req, _ := http.NewRequest(method, e.base+path, strings.NewReader("{}"))
		if method == "POST" {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for k, v := range h {
			if k == "Host" {
				req.Host = v
			} else {
				req.Header.Set(k, v)
			}
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Error("CORS must stay closed")
		}
		return res.StatusCode
	}
	for _, p := range []string{"overview", "sessions", "sessions/x", "quotas", "attention", "approvals", "providers", "runtimes", "external-agents", "events"} {
		for _, tok := range []string{"", "wrong", e.token + "x"} {
			if c := do("GET", "/api/v1/"+p, tok, nil); c != 401 {
				t.Errorf("GET %s with %.5q: %d", p, tok, c)
			}
		}
	}
	for _, p := range []string{"sessions", "sessions/x/continue", "sessions/x/interrupt", "sessions/x/stop", "approvals/x", "attention/dismiss", "login-codes", "logout"} {
		if c := do("POST", "/api/v1/"+p, "", nil); c != 401 {
			t.Errorf("POST %s: %d", p, c)
		}
	}
	const ov = "/api/v1/overview"
	for name, tc := range map[string]struct {
		method, path string
		h            map[string]string
		want         int
	}{
		"rebound host":          {"GET", ov, map[string]string{"Host": "evil.example:80"}, 421},
		"foreign origin":        {"GET", ov, map[string]string{"Origin": "http://evil.example"}, 403},
		"other localhost port":  {"POST", "/api/v1/sessions", map[string]string{"Origin": "http://127.0.0.1:5173"}, 403},
		"null origin":           {"POST", "/api/v1/sessions", map[string]string{"Origin": "null"}, 403},
		"cross-site fetch":      {"POST", "/api/v1/sessions", map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		"same-site fetch":       {"GET", ov, map[string]string{"Sec-Fetch-Site": "same-site"}, 403},
		"form post":             {"POST", "/api/v1/sessions", map[string]string{"Content-Type": "text/plain"}, 415},
		"token in query string": {"GET", ov + "?token=" + e.token, map[string]string{"Authorization": ""}, 401},
		"same origin":           {"GET", ov, map[string]string{"Origin": e.base, "Sec-Fetch-Site": "same-origin"}, 200},
	} {
		if c := do(tc.method, tc.path, e.token, tc.h); c != tc.want {
			t.Errorf("%s: %d, want %d", name, c, tc.want)
		}
	}
	if c := do("POST", "/api/v1/login-codes", e.token, nil); c != 403 {
		t.Errorf("a browser token created a login code: %d", c)
	}
	for range 7 {
		e.post("/login", map[string]any{"code": "AAAAA-AAAAA"}, 401, nil)
	}
	e.post("/logout", nil, 200, nil)
	if c := do("GET", ov, e.token, nil); c != 401 {
		t.Errorf("token works after logout: %d", c)
	}
	for _, a := range []string{"0.0.0.0:0", ":0", "192.168.1.5:0", "example.com:80"} {
		if l, err := Listen(a); err == nil {
			l.Close()
			t.Errorf("listened on %s", a)
		}
	}
}

func TestLoginCodeWorksOnceAndLocksAfterGuesses(t *testing.T) {
	a, err := OpenAuth(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	code, _, _ := a.NewCode()
	tok, _, err := a.Redeem(strings.ToLower(code))
	if err != nil || !a.valid(tok) {
		t.Fatal("valid code refused")
	}
	if _, _, err := a.Redeem(code); err == nil {
		t.Error("code worked twice")
	}
	code, _, _ = a.NewCode()
	for range codeTries {
		_, _, _ = a.Redeem("WRONG")
	}
	if _, _, err := a.Redeem(code); err == nil {
		t.Error("code survived repeated guesses")
	}
	b, _ := os.ReadFile(filepath.Join(a.dir, sessionsFile))
	if strings.Contains(string(b), tok) {
		t.Error("browser token stored in clear")
	}
}

func TestInvalidStartsAreRefused(t *testing.T) {
	t.Parallel()
	e := start(t, "20ms")
	base := map[string]any{"provider": "codex", "workspace": e.root + "/repo", "prompt": "x"}
	for name, change := range map[string]map[string]any{
		"offline runtime": {"runtime": "linux-bwrap"}, "unknown runtime": {"runtime": "docker"}, "unknown provider": {"provider": "antigravity"},
		"no prompt": {"prompt": "  "}, "not a repo": {"workspace": e.root}, "relative": {"workspace": "repo"}, "bad access": {"access": "full"}, "unknown field": {"sandbox": "off"},
	} {
		body := map[string]any{}
		for k, v := range base {
			body[k] = v
		}
		for k, v := range change {
			body[k] = v
		}
		if code, b := e.request("POST", "/sessions", body, nil); code != 400 {
			t.Errorf("%s: %d %s", name, code, b)
		}
	}
	if n := len(e.overview().Sessions); n != 0 {
		t.Errorf("refused starts left %d sessions", n)
	}
}

func TestEventStreamDeliversLiveChanges(t *testing.T) {
	t.Parallel()
	e := start(t, "20ms")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", e.base+"/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	id := e.start("codex", "look")
	sc, last := bufio.NewScanner(res.Body), int64(0)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		var ev event
		if !ok || json.Unmarshal([]byte(data), &ev) != nil || ev.Type == "" {
			continue
		}
		if ev.Seq <= last || ev.SessionID != id {
			t.Fatalf("out of order or foreign event %+v after %d", ev, last)
		}
		last = ev.Seq
		if ev.Type == "turn.completed" {
			return
		}
	}
	t.Fatal("stream ended before the turn completed")
}
