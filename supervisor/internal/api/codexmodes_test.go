//go:build linux

package api

import (
	"bytes"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-supervisor/internal/conversation"
	"agent-supervisor/internal/supervisor"
)

// writable turns a finished session into one from before Codex's writing modes were turned off.
func (e *env) writable(id, mode string) {
	e.t.Helper()
	db, err := sql.Open("sqlite", e.root+"/state/supervisor.db")
	if err != nil {
		e.t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE sessions SET access_mode = ? WHERE session_id = ?`, mode, id); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) endProcess(id string) {
	e.t.Helper()
	e.post("/sessions/"+id+"/stop", nil, 200, nil)
	e.wait("the process to end", func() bool { return e.detail(id).Session.Live.Kind != supervisor.KindActive })
}

func TestCodexWritingModesAreOff(t *testing.T) {
	t.Parallel()
	e := start(t, "20ms")
	for _, mode := range []string{"workspace_write", "unrestricted_commands", "isolated_commands"} {
		code, b := e.request("POST", "/sessions", map[string]any{"provider": "codex", "workspace": e.root + "/repo", "prompt": "x", "access": mode}, nil)
		if code != 400 || !strings.Contains(b, "Read only") {
			t.Errorf("%s: %d %s", mode, code, b)
		}
	}
	if n := len(e.overview().Sessions); n != 0 {
		t.Fatalf("%d sessions were created", n)
	}
	for _, mode := range []string{"workspace_write", "unrestricted_commands", ""} {
		id := e.start("codex", "look")
		e.waitState(id, "awaiting_input")
		e.endProcess(id)
		e.writable(id, mode)
		go1 := "/sessions/" + id + "/continue"
		if l := e.detail(id).Session.Live; l.Continue.Allowed || !l.ContinueReadOnly || !strings.Contains(l.Continue.Reason, "without asking") {
			t.Errorf("%q: %+v", mode, l)
		}
		e.post(go1, map[string]any{"prompt": "x"}, 409, nil)
		for _, other := range []string{"unrestricted_commands", "workspace_write", "isolated_commands", "nonsense"} {
			want := 400
			if other == mode {
				want = 409
			}
			e.post(go1, map[string]any{"prompt": "x", "access": other}, want, nil)
		}
		if r := e.detail(id).Session.Runs; r != 1 {
			t.Errorf("%q: %d runs after refusals", mode, r)
		}
		e.post(go1, map[string]any{"prompt": "x", "access": "read_only"}, 200, nil)
		e.wait("the read-only run", func() bool { s := e.detail(id).Session; return s.Runs == 2 && s.State == "awaiting_input" })
		if s := e.detail(id).Session; s.Isolation.Configured != "read_only" || !strings.Contains(string(s.Isolation.ProviderReported), "readOnly") || !s.Live.Continue.Allowed {
			t.Errorf("%q: %+v", mode, s)
		}
		// The choice lasts.
		e.endProcess(id)
		e.post(go1, map[string]any{"prompt": "x", "access": mode}, map[bool]int{true: 200, false: 400}[mode == ""], nil)
	}
	// Nobody can widen a Claude session this way either.
	id := e.start("claude-code", "look")
	e.waitState(id, "completed")
	e.post("/sessions/"+id+"/continue", map[string]any{"prompt": "x", "access": "unrestricted_commands"}, 400, nil)
}

func TestCodexThatIgnoresItsSandboxIsStopped(t *testing.T) {
	t.Parallel()
	e := start(t, "20ms")
	id := e.start("codex", "look")
	e.waitState(id, "awaiting_input")
	e.endProcess(id)
	_ = os.WriteFile(e.root+"/codex-home/ignore-sandbox", nil, 0o600)
	e.post("/sessions/"+id+"/continue", map[string]any{"prompt": "x"}, 200, nil)
	e.waitState(id, "failed")
	new := e.start("codex", "look")
	d := e.waitState(new, "failed")
	if len(d.Turns) != 0 || len(d.Tools) != 0 || !strings.Contains(e.conversation(new).last(conversation.Notice).Text, "did not confirm") {
		t.Errorf("a turn ran: %+v", d)
	}
}

func TestSavedCodexRulesKeepCodexFromStarting(t *testing.T) {
	t.Parallel()
	e := start(t, "20ms")
	id := e.start("codex", "look")
	e.waitState(id, "awaiting_input")
	rules := e.root + "/codex-home/rules"
	_ = os.Mkdir(rules, 0o700)
	_ = os.WriteFile(rules+"/default.rules", []byte("# nothing here\n\n"), 0o600)
	e.post("/sessions/"+id+"/continue", map[string]any{"prompt": "x"}, 200, nil)
	e.waitState(id, "awaiting_input")
	_ = os.WriteFile(rules+"/default.rules", []byte("# saved by Codex\nprefix_rule(pattern=[\"touch\"])\n"), 0o600)
	if code, b := e.request("POST", "/sessions", map[string]any{"provider": "codex", "workspace": e.root + "/repo", "prompt": "x"}, nil); code != 400 || !strings.Contains(b, "default.rules") {
		t.Errorf("start: %d %s", code, b)
	}
	e.wait("the turn to end", func() bool { return e.detail(id).Session.Live.Continue.Allowed })
	e.post("/sessions/"+id+"/continue", map[string]any{"prompt": "x"}, 400, nil) // on the live process
	e.endProcess(id)
	e.post("/sessions/"+id+"/continue", map[string]any{"prompt": "x"}, 400, nil) // in a new one
}

func TestProtectedFileAmongOthersIsRefused(t *testing.T) {
	t.Parallel()
	e := start(t, "20ms")
	id := e.start("codex", "plant")
	d := e.waitState(id, "awaiting_input")
	if d.lastTool().Status != "denied" || e.has("src/date.js") || e.has("sub") {
		t.Errorf("%+v", d.lastTool())
	}
	asked := false
	for _, ev := range d.Events {
		asked = asked || ev.Type == "session.state_changed" && strings.Contains(string(ev.Payload), "awaiting_approval")
		if ev.Type == "approval.decided" && !strings.Contains(string(ev.Payload), "forbidden_change") {
			t.Errorf("decided: %s", ev.Payload)
		}
	}
	if asked || !strings.Contains(e.conversation(id).last(conversation.Notice).Text, "nothing in it was applied") {
		t.Errorf("asked a person: %v; notice %q", asked, e.conversation(id).last(conversation.Notice).Text)
	}
}

// What a person approved must still be true when Codex is told.
func TestFileChangedWhileAskingIsNotOverwritten(t *testing.T) {
	t.Parallel()
	e := start(t, "20ms")
	id := e.start("codex", "patch")
	p := e.approval(id)
	_ = os.MkdirAll(e.root+"/repo/src", 0o755)
	_ = os.WriteFile(e.root+"/repo/src/date.js", []byte("mine"), 0o644)
	e.decide(p, "approve_once", 200)
	d := e.waitState(id, "awaiting_input")
	if b, _ := os.ReadFile(e.root + "/repo/src/date.js"); string(b) != "mine" || d.lastTool().Status != "denied" || !strings.Contains(e.conversation(id).last(conversation.Notice).Text, "changed after") {
		t.Errorf("%q %+v", b, d.lastTool())
	}
}

// A conflict is told to Claude and to the person, and the project's version stays.
func TestConflictsAreReported(t *testing.T) {
	t.Parallel()
	e := isolated(t, nil)
	id, p := e.command("echo command > a.txt; echo command > b.txt; touch made; sleep 2")
	e.decide(p, "approve_once", 200)
	e.wait("the command to write", func() bool { return inLayer(e.root, "made") != "" })
	_ = os.WriteFile(e.root+"/repo/a.txt", []byte("mine"), 0o644)
	e.waitState(id, "completed")
	b, _ := os.ReadFile(e.root + "/repo/a.txt")
	notes := ""
	for _, n := range e.conversation(id).last(conversation.ToolCall).Tool.Notes {
		notes += n.Kind + ":" + strings.Join(n.Paths, ",") + " "
	}
	seen := false
	for _, a := range e.overview().Attention {
		seen = seen || a.SessionID == id && strings.Contains(a.Title, "your version was kept") && a.Detail == "a.txt"
	}
	if string(b) != "mine" || !e.has("b.txt") || notes != "conflict:a.txt " || !seen || !strings.Contains(e.output(id), "changed in the workspace while the command ran: a.txt.") {
		t.Errorf("file %q, notes %q, attention %v, output %q", b, notes, seen, e.output(id))
	}
}

// If the supervisor is killed while it copies, the next one says so and does not run the command again.
func TestSupervisorKilledWhileCopying(t *testing.T) {
	t.Parallel()
	if os.Getenv("AGSUP_BWRAP") == "" {
		t.Skip("no bubblewrap")
	}
	root := newRoot(t, "20ms")
	self, _ := os.Executable()
	cmd := exec.Command(self)
	// The first file is seen in the workspace long before the last of 20,000 is copied.
	cmd.Env = append(os.Environ(), "TEST_ROLE=serve", "TEST_ROOT="+root, "TEST_APPROVE=1", "TEST_ACCESS=isolated_commands",
		"TEST_PROMPT=run: echo ran >> runs; mkdir out; cd out; seq 20000 | split -l 1 -a 5; echo END > ../zz")
	var said bytes.Buffer
	cmd.Stdout, cmd.Stderr = &said, &said
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	copied := func() int { l, _ := os.ReadDir(root + "/repo/out"); return len(l) }
	for end := time.Now().Add(90 * time.Second); copied() < 50 && time.Now().Before(end); time.Sleep(time.Millisecond) {
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	n := copied()
	if n < 50 || n >= 20000 {
		t.Fatalf("killed too late or too early: %d files; %q\n%s", n, said.String(), recorded(t, root))
	}
	time.Sleep(300 * time.Millisecond) // the agent, left behind, gives up
	e := open(t, testConfig(root), root)
	var item *supervisor.AttentionItem
	for _, a := range e.overview().Attention {
		if strings.Contains(a.Title, "copy is incomplete") {
			item = &a
		}
	}
	if item == nil || !strings.Contains(item.Detail, "not run again") || !strings.Contains(item.Detail, "Applied (") || !strings.Contains(item.Detail, "Not applied (") {
		t.Fatalf("not reported: %+v", item)
	}
	t.Logf("%d of 20000 copied; %.300s", n, item.Detail)
	if !strings.Contains(e.conversation(item.SessionID).last(conversation.Notice).Text, "copy is incomplete") {
		t.Error("the session does not say it")
	}
	_, file, _ := strings.Cut(item.Detail, "The full list is in ")
	full, _ := os.ReadFile(strings.TrimSuffix(file, "."))
	if c := strings.Count(string(full), "\"out/x"); c != 20000 {
		t.Errorf("%d of 20000 files are listed in %q", c, file)
	}
	files, _ := os.ReadDir(root + "/repo/out")
	for _, f := range files {
		if b, _ := os.ReadFile(root + "/repo/out/" + f.Name()); len(b) == 0 || b[len(b)-1] != '\n' || strings.HasPrefix(f.Name(), ".limctl") {
			t.Errorf("%s: %q", f.Name(), b)
		}
	}
	layers, _ := filepath.Glob(root + "/state/layers/*")
	if e.has("runs") || e.has("zz") || len(layers) != 0 { // in order of name, both would come after out/
		t.Errorf("it was continued or run again; layers %v", layers)
	}
}
