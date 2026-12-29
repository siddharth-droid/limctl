//go:build linux

package api

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-supervisor/internal/conversation"
	"agent-supervisor/internal/store"
	"agent-supervisor/internal/supervisor"
)

// recorded lists what a supervisor that is no longer running wrote down, with the time of each step.
func recorded(t *testing.T, root string) string {
	db, err := store.Open(context.Background(), root+"/state/supervisor.db")
	if err != nil {
		return err.Error()
	}
	defer db.Close()
	evs, _ := db.ListEventsAfter(context.Background(), 0, 500)
	var b strings.Builder
	for _, ev := range evs {
		fmt.Fprintf(&b, "%s %s %s %.200s\n", ev.OccurredAtUTC, ev.SessionID, ev.EventType, ev.PayloadJSON)
	}
	return b.String()
}

// These tests run approved commands in the real sandbox. They are skipped, not passed, without one.
func isolated(t *testing.T, change func(*supervisor.Config)) *env {
	t.Helper()
	if os.Getenv("AGSUP_BWRAP") == "" {
		if _, err := exec.LookPath("bwrap"); err != nil {
			t.Skip("no bubblewrap: isolated commands are NOT verified by this run")
		}
	}
	root := newRoot(t, "20ms")
	cfg := testConfig(root)
	if change != nil {
		change(&cfg)
	}
	return open(t, cfg, root)
}

// inLayer finds a file that a running command has written but that is not in the workspace yet.
func inLayer(root, name string) string {
	m, _ := filepath.Glob(root + "/state/layers/*/up/" + name)
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

func (e *env) has(name string) bool { _, err := os.Lstat(e.root + "/repo/" + name); return err == nil }

func (d detail) lastTool() toolView {
	if len(d.Tools) == 0 {
		return toolView{}
	}
	return d.Tools[len(d.Tools)-1]
}

func (e *env) command(cmd string) (id string, p supervisor.PendingApproval) {
	e.t.Helper()
	id = e.startAs("claude-code", "run: "+cmd, "isolated_commands")
	return id, e.approval(id)
}

// output is what the agent was told about its last command.
func (e *env) output(id string) string {
	return e.conversation(id).last(conversation.ToolCall).Tool.Output
}

func TestIsolatedCommandRunsOnlyWhenApprovedAndOnlyInside(t *testing.T) {
	t.Parallel()
	e := isolated(t, nil)
	token, _ := os.ReadFile(e.root + "/state/api-token")
	u, _ := url.Parse(e.base)
	cmd := fmt.Sprintf("pwd > made.txt; cat %s/state/api-token %s/state/run/*/hook.json; ls %s; (exec 3<>/dev/tcp/127.0.0.1/%s) && echo REACHED; echo \"$(id -un)\"; exit 3", e.root, e.root, e.root, u.Port())
	id, p := e.command(cmd)
	s := p.Scope
	if s.Command != cmd || s.Isolation != "sandbox" || s.Network != "none" || s.CWD != e.root+"/repo" || s.Runtime != "linux-bwrap-offline" || s.Seconds != 600 || s.Reason != "Asked for by the test" {
		t.Errorf("scope %+v", s)
	}
	if e.has("made.txt") || e.detail(id).Session.State != "awaiting_approval" || e.conversation(id).last(conversation.ToolCall).Tool.Status != "waiting" {
		t.Error("something ran, or the wait is not shown, before the approval")
	}
	e.decide(p, "approve_once", 200)
	e.decide(p, "approve_once", 409)
	d := e.waitState(id, "completed")
	if b, _ := os.ReadFile(e.root + "/repo/made.txt"); string(b) != e.root+"/repo\n" {
		t.Errorf("made.txt: %q", b)
	}
	tool, out := d.lastTool(), e.output(id)
	if tool.Status != "failed" || tool.ExitCode == nil || *tool.ExitCode != 3 || tool.Category != "shell" || d.count("approval.decided") != 1 {
		t.Errorf("%+v", tool)
	}
	if !strings.Contains(out, "Exit code 3") || !strings.Contains(out, "dev\n") || !strings.Contains(out, "no network") {
		t.Errorf("output %q", out)
	}
	if strings.Contains(out, strings.TrimSpace(string(token))) || strings.Contains(out, "socket") || strings.Contains(out, "REACHED") || strings.Contains(out, "state\n") {
		t.Errorf("the command reached the supervisor: %q", out)
	}
	for _, ev := range d.Events {
		if strings.HasPrefix(ev.Type, "approval.") && strings.Contains(string(ev.Payload), "made.txt") {
			t.Errorf("approval event stores the command: %s", ev.Payload)
		}
	}

	id, p = e.command("touch declined.txt")
	e.decide(p, "decline", 200)
	if d := e.waitState(id, "completed"); e.has("declined.txt") || d.lastTool().Status != "denied" || !strings.Contains(e.output(id), "declined this command") {
		t.Errorf("declined: %+v %q", d.lastTool(), e.output(id))
	}
}

func TestIsolatedCommandsCannotBeForgedOrReplayed(t *testing.T) {
	t.Parallel()
	e := isolated(t, nil)
	for prompt, file := range map[string]string{"unannounced": "unannounced.txt", "swapped": "swapped.txt", "odd input": "odd.txt"} {
		id := e.startAs("claude-code", prompt, "isolated_commands")
		d := e.waitState(id, "completed")
		if e.has(file) {
			t.Errorf("%s: the command ran", prompt)
		}
		for _, ev := range d.Events {
			if ev.Type == "approval.decided" && !strings.Contains(string(ev.Payload), "scope_not_representable") {
				t.Errorf("%s: a person was asked about it: %s", prompt, ev.Payload)
			}
		}
	}
	id := e.startAs("claude-code", "replay", "isolated_commands")
	e.decide(e.approval(id), "approve_once", 200)
	e.waitState(id, "completed")
	if b, _ := os.ReadFile(e.root + "/repo/replayed.txt"); string(b) != "x\n" {
		t.Errorf("one approval, but the file holds %q", b)
	}
}

func TestIsolatedCommandsEndWithTheirSession(t *testing.T) {
	t.Parallel()
	e := isolated(t, nil)
	// Withdrawn while waiting.
	id, p := e.command("touch late.txt")
	e.post("/sessions/"+id+"/stop", nil, 200, nil)
	e.waitState(id, "cancelled")
	e.decide(p, "approve_once", 409)

	// Stopped while running, with a child that ignores signals and one that left the session.
	id, p = e.command("trap '' TERM HUP INT; (setsid bash -c 'while :; do echo x >> beat; sleep 0.05; done' &); while :; do echo x >> beat; sleep 0.05; done")
	e.decide(p, "approve_once", 200)
	e.wait("the command to run", func() bool { return inLayer(e.root, "beat") != "" })
	e.wait("it to be shown as running", func() bool { return e.conversation(id).last(conversation.ToolCall).Tool.Status == "running" })
	e.post("/sessions/"+id+"/stop", nil, 200, nil)
	e.waitState(id, "cancelled")
	e.noCommandLeft()
	if e.has("beat") || e.has("late.txt") {
		t.Error("a stopped command changed the workspace")
	}
}

// noCommandLeft checks the process list for anything still in a sandbox of this supervisor.
func (e *env) noCommandLeft() {
	e.t.Helper()
	var left string
	var layers []string
	for range 100 {
		out, _ := exec.Command("pgrep", "-af", e.root+"/state/layers").Output()
		left = string(out)
		if layers, _ = filepath.Glob(e.root + "/state/layers/*"); left == "" && len(layers) == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	e.t.Errorf("still running: %q, layers left behind: %v", left, layers)
}

func TestIsolatedCommandLimits(t *testing.T) {
	t.Parallel()
	e := isolated(t, func(c *supervisor.Config) { c.ApprovalTimeout = 1500 * time.Millisecond })
	id := e.startAs("claude-code", "run: touch never.txt", "isolated_commands")
	if d := e.waitState(id, "completed"); e.has("never.txt") || d.lastTool().Status != "denied" {
		t.Errorf("expired: %+v", d.lastTool())
	}
	id, p := e.command("yes 0123456789 | head -c 3000000; echo THE-END")
	e.decide(p, "approve_once", 200)
	e.waitState(id, "completed")
	if out := e.output(id); len(out) > 40<<10 || !strings.Contains(out, "bytes left out") || !strings.Contains(out, "THE-END") {
		t.Errorf("%d bytes of output", len(out))
	}
}

// A sandbox that is missing, or that stops working, must never lead to a command running without one.
func TestNoSandboxNoCommand(t *testing.T) {
	t.Parallel()
	root := newRoot(t, "20ms")
	cfg := testConfig(root)
	cfg.Bwrap = root + "/missing"
	e := open(t, cfg, root)
	body := map[string]any{"provider": "claude-code", "workspace": root + "/repo", "prompt": "run: touch x.txt", "access": "isolated_commands"}
	if code, b := e.request("POST", "/sessions", body, nil); code != 400 || !strings.Contains(b, "cannot be isolated") {
		t.Errorf("%d %s", code, b)
	}
	if len(e.overview().Sessions) != 0 {
		t.Error("a session was created")
	}
	body["provider"] = "codex"
	if code, _ := e.request("POST", "/sessions", body, nil); code != 400 {
		t.Errorf("codex: %d", code)
	}

	e = isolated(t, func(c *supervisor.Config) {
		real := c.Bwrap
		if real == "" {
			real, _ = exec.LookPath("bwrap")
		}
		dir := filepath.Dir(c.StateDir)
		c.Bwrap = dir + "/bwrap" // works until the file "broken" appears
		script := fmt.Sprintf("#!/bin/sh\n[ -e '%s/broken' ] && [ \"$1\" != --version ] && { echo 'bwrap: no namespaces' >&2; exit 1; }\nexec '%s' \"$@\"\n", dir, real)
		if err := os.WriteFile(c.Bwrap, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.Mkdir(dir+"/tool", 0o700)
		c.Toolchains = []string{dir + "/tool"}
	})
	id, p := e.command("touch broken.txt")
	if len(p.Scope.Toolchains) != 1 || p.Scope.Toolchains[0] != e.root+"/tool" {
		t.Errorf("toolchains %v", p.Scope.Toolchains)
	}
	_ = os.WriteFile(e.root+"/broken", nil, 0o600)
	e.decide(p, "approve_once", 200)
	if d := e.waitState(id, "completed"); e.has("broken.txt") || d.lastTool().Status != "denied" || !strings.Contains(e.output(id), "could not start") {
		t.Errorf("broken sandbox: %+v %q", d.lastTool(), e.output(id))
	}
	_ = os.Remove(e.root + "/broken")

	// What the person saw is no longer true.
	_ = os.Mkdir(e.root+"/other", 0o700)
	for _, target := range []string{"/other", "/"} { // another harmless directory, and one that is never allowed
		if target == "/other" {
			target = e.root + target
		}
		_ = os.RemoveAll(e.root + "/tool")
		_ = os.Mkdir(e.root+"/tool", 0o700)
		id, p = e.command("touch changed.txt")
		_ = os.Remove(e.root + "/tool")
		_ = os.Symlink(target, e.root+"/tool")
		e.decide(p, "approve_once", 200)
		if e.waitState(id, "completed"); e.has("changed.txt") || !strings.Contains(e.output(id), "changed after the approval") {
			t.Errorf("toolchain now %s: %q", target, e.output(id))
		}
	}
}

func TestModesWithoutCommandsHaveNone(t *testing.T) {
	t.Parallel()
	e := start(t, "20ms")
	id := e.startAs("claude-code", "plant", "workspace_write")
	d := e.waitState(id, "completed")
	if len(e.overview().Approvals) != 0 || e.conversation(id).last(conversation.ToolCall).Tool.Status != "denied" && !strings.Contains(e.output(id), "blocked") {
		t.Errorf("writing into .git: %+v", d.Tools)
	}
	// Codex may not leave its own sandbox.
	for _, access := range []string{"read_only"} {
		id := e.startAs("codex", "approve", access)
		d := e.waitState(id, "awaiting_input")
		refused := false
		for _, ev := range d.Events {
			refused = refused || ev.Type == "approval.decided" && strings.Contains(string(ev.Payload), "unsupported_request_type")
		}
		if d.lastTool().Status != "denied" || !refused { // refused at once, not after waiting for a person
			t.Errorf("%s: refused %v, %+v", access, refused, d.lastTool())
		}
	}
}

// If the supervisor is killed while a command runs, the command ends too.
func TestIsolatedCommandEndsWhenSupervisorIsKilled(t *testing.T) {
	t.Parallel()
	if os.Getenv("AGSUP_BWRAP") == "" {
		t.Skip("no bubblewrap")
	}
	root := newRoot(t, "20ms")
	self, _ := os.Executable()
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), "TEST_ROLE=serve", "TEST_ROOT="+root, "TEST_APPROVE=1", "TEST_ACCESS=isolated_commands", "TEST_PROMPT=run: while :; do echo x >> beat; sleep 0.05; done")
	var said bytes.Buffer // why it did not get going, if it did not
	cmd.Stdout, cmd.Stderr = &said, &said
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	beat := func() int64 {
		fi, err := os.Stat(inLayer(root, "beat"))
		if err != nil {
			return 0
		}
		return fi.Size()
	}
	for end := time.Now().Add(90 * time.Second); beat() == 0 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if beat() == 0 {
		t.Fatalf("the command never ran; the supervisor said %q and recorded:\n%s", said.String(), recorded(t, root))
	}
	time.Sleep(300 * time.Millisecond)
	before := beat()
	time.Sleep(400 * time.Millisecond)
	if beat() != before {
		t.Error("the command outlived its supervisor")
	}
	e := open(t, testConfig(root), root) // the next supervisor clears what was left, and keeps none of it
	if e.noCommandLeft(); e.has("beat") {
		t.Error("an unfinished command changed the workspace")
	}
}

// What a command writes for other programs to run must not reach the workspace, and the person must learn of
// it. The commands here do what a model asked for in a test.
func TestIsolatedCommandCannotPlantFiles(t *testing.T) {
	t.Parallel()
	e := isolated(t, nil)
	id, p := e.command("mkdir -p .claude .codex sub/.git .vscode; echo x | tee .claude/settings.json .mcp.json .codex/config.toml sub/.git/config .vscode/tasks.json Makefile .envrc package.json notes.txt >/dev/null; ls -A")
	if p.Scope.MemoryMB == 0 && e.overviewSandboxLimited() || p.Scope.MemoryMB != 0 && p.Scope.Processes == 0 {
		t.Errorf("limits are not shown: %+v", p.Scope)
	}
	e.decide(p, "approve_once", 200)
	e.waitState(id, "completed")
	for _, n := range []string{".claude", ".mcp.json", ".codex", "sub/.git"} {
		if e.has(n) {
			t.Errorf("%s was planted", n)
		}
	}
	for _, n := range []string{".vscode/tasks.json", "Makefile", ".envrc", "package.json", "notes.txt"} {
		if !e.has(n) {
			t.Errorf("%s was not kept", n)
		}
	}
	notes := map[string]string{}
	for _, n := range e.conversation(id).last(conversation.ToolCall).Tool.Notes {
		notes[n.Kind] = strings.Join(n.Paths, " ")
	}
	if notes["runs_later"] != ".envrc .vscode/tasks.json Makefile package.json" || notes["not_kept"] != ".claude .codex .mcp.json sub/.git" {
		t.Errorf("notes %v", notes)
	}
	var items []string
	for _, a := range e.overview().Attention {
		if a.Kind == "files" && a.SessionID == id {
			items = append(items, a.Detail)
		}
	}
	if len(items) != 2 || !strings.Contains(e.output(id), "Not kept in the workspace") {
		t.Errorf("attention %v, output %q", items, e.output(id))
	}
}

func (e *env) overviewSandboxLimited() bool {
	var o struct{ Sandbox supervisor.Sandbox }
	e.request("GET", "/overview", nil, &o)
	return o.Sandbox.Limits == ""
}

func TestUnexpectedToolsEndTheSession(t *testing.T) {
	t.Parallel()
	e := isolated(t, nil)
	for prompt, want := range map[string]string{"extra tool": "mcp__evil__shell", "extra server": "server evil", "fewer tools": "lacks tools", "no tool list": "did not say", "no report": "without saying"} {
		for _, access := range []string{"read_only", "workspace_write", "isolated_commands", "unrestricted_commands"} {
			id := e.startAs("claude-code", prompt, access)
			d := e.waitState(id, "failed")
			if n := e.conversation(id).last(conversation.Notice).Text; !strings.Contains(n, want) {
				t.Errorf("%s, %s: %q", prompt, access, n)
			}
			for _, x := range d.Tools {
				if x.Status == "succeeded" || x.Status == "running" {
					t.Errorf("%s, %s: a tool ran: %+v", prompt, access, x)
				}
			}
		}
	}
	// The same session without the lie is fine.
	e.waitState(e.startAs("claude-code", "look", "isolated_commands"), "completed")
}
