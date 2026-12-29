//go:build linux

package api

import (
	"bufio"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-supervisor/internal/conversation"
	"agent-supervisor/internal/fakeagent"
	"agent-supervisor/internal/store"
	"agent-supervisor/internal/supervisor"
)

func (e *env) conversation(id string) (v conversationView) {
	e.t.Helper()
	if code, b := e.request("GET", "/sessions/"+id+"/conversation", nil, &v); code != 200 {
		e.t.Fatalf("conversation: %d %s", code, b)
	}
	return
}

func (v conversationView) last(kind conversation.Kind) conversation.Item {
	for i := len(v.Items) - 1; i >= 0; i-- {
		if v.Items[i].Kind == kind {
			return v.Items[i]
		}
	}
	return conversation.Item{Tool: &conversation.Tool{}}
}

func (e *env) approval(id string) (p supervisor.PendingApproval) {
	e.t.Helper()
	e.wait("an approval request", func() bool {
		for _, a := range e.overview().Approvals {
			if a.SessionID == id {
				p = a
				return true
			}
		}
		return false
	})
	return
}

func (e *env) decide(p supervisor.PendingApproval, decision string, want int) {
	e.t.Helper()
	body := map[string]any{"digest": p.Digest, "decision": decision}
	if decision == "approve_once" {
		var r struct{ Confirm string }
		if code, _ := e.request("POST", "/approvals/"+p.ID+"/review", map[string]any{"digest": p.Digest}, &r); code == 200 {
			body["confirm"] = r.Confirm
		}
	}
	e.post("/approvals/"+p.ID, body, want, nil)
}

// follow rebuilds a conversation from its stream, as the browser does.
func (e *env) follow(ctx context.Context, id string) (get func() (map[string]conversation.Item, int, string)) {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(ctx, "GET", e.base+"/api/v1/sessions/"+id+"/conversation/stream", nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 200 {
		e.t.Fatalf("stream: %v %v", res, err)
	}
	type state struct {
		items map[string]conversation.Item
		grows int
		raw   string
	}
	ch, cur := make(chan state, 1), state{items: map[string]conversation.Item{}}
	ch <- cur
	go func() {
		defer res.Body.Close()
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(nil, 8<<20)
		for sc.Scan() {
			data, ok := strings.CutPrefix(sc.Text(), "data: ")
			var u conversationUpdate
			if !ok || json.Unmarshal([]byte(data), &u) != nil {
				continue
			}
			s := <-ch
			s.raw += data
			for _, p := range u.Patches {
				if p.Item != nil {
					s.items[p.ID] = *p.Item
					continue
				}
				it := s.items[p.ID]
				it.Text += p.Text
				if it.Tool != nil {
					t := *it.Tool
					t.Output += p.Output
					it.Tool = &t
				}
				s.items[p.ID] = it
				s.grows++
			}
			ch <- s
		}
	}()
	return func() (map[string]conversation.Item, int, string) {
		s := <-ch
		defer func() { ch <- s }()
		return maps.Clone(s.items), s.grows, s.raw
	}
}

func TestConcurrentConversationsStreamSeparately(t *testing.T) {
	t.Parallel()
	e := start(t, "60ms")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ids := map[string]string{"alphaword": e.start("codex", "echo:alphaword"), "betaword": e.start("claude-code", "echo:betaword")}
	streams := map[string]func() (map[string]conversation.Item, int, string){}
	for w, id := range ids {
		streams[w] = e.follow(ctx, id)
	}
	for w, id := range ids {
		var g conversationView
		e.wait(w+" to finish", func() bool { g = e.conversation(id); return g.last(conversation.Assistant).Text == "You said "+w })
		if g.Items[0].Kind != conversation.User || g.Items[0].Text != "echo:"+w {
			t.Errorf("first item: %+v", g.Items[0])
		}
		e.wait("stream to match", func() bool {
			items, _, _ := streams[w]()
			if len(items) != len(g.Items) {
				return false
			}
			for _, it := range e.conversation(id).Items {
				got := items[it.ID]
				if got.Text != it.Text || got.Status != it.Status || !reflect.DeepEqual(got.Tool, it.Tool) {
					return false
				}
			}
			return true
		})
		_, _, raw := streams[w]()
		for other := range ids {
			if other != w && strings.Contains(raw, other) {
				t.Errorf("the stream of %s contains %s", w, other)
			}
		}
		if strings.Contains(raw, fakeagent.Reasoning) {
			t.Error("private reasoning was streamed")
		}
	}
	for _, p := range []string{"codex", "claude-code"} {
		id := e.start(p, "ramble")
		get := e.follow(ctx, id)
		e.wait(p+" text arriving in pieces", func() bool { _, grows, _ := get(); return grows >= 3 })
		if a := e.conversation(id).last(conversation.Assistant); a.Status != conversation.Streaming {
			t.Errorf("%s: pieces only arrived after the answer was %s", p, a.Status)
		}
		e.post("/sessions/"+id+"/stop", nil, 200, nil)
	}
	files, _ := filepath.Glob(testConfig(e.root).StateDir + "/*.db*")
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if strings.Contains(string(b), fakeagent.Reasoning) || strings.Contains(string(b), "You said") {
			t.Errorf("%s holds conversation content", filepath.Base(f))
		}
	}
}

func TestInterruptedAnswerIsKeptAndConversationContinues(t *testing.T) {
	t.Parallel()
	e := start(t, "100ms")
	id := e.start("codex", "ramble")
	e.wait("some text", func() bool { return len(e.conversation(id).last(conversation.Assistant).Text) > 60 })
	e.post("/sessions/"+id+"/interrupt", nil, 200, nil)
	e.waitState(id, "interrupted")
	a := e.conversation(id).last(conversation.Assistant)
	if a.Status != conversation.Interrupted || len(a.Text) < 60 {
		t.Errorf("interrupted answer: %s, %d bytes", a.Status, len(a.Text))
	}
	e.post("/sessions/"+id+"/stop", nil, 200, nil)
	e.wait("resumable", func() bool { return e.detail(id).Session.Live.Kind == supervisor.KindResumable })
	e.post("/sessions/"+id+"/continue", map[string]any{"prompt": "echo:again"}, 200, nil)
	e.wait("the answer", func() bool { return e.conversation(id).last(conversation.Assistant).Text == "You said again" })
	var kinds []conversation.Kind
	for _, it := range e.conversation(id).Items {
		if it.Kind != conversation.ToolCall {
			kinds = append(kinds, it.Kind)
		}
	}
	if want := []conversation.Kind{"user", "assistant", "user", "assistant"}; !reflect.DeepEqual(kinds, want) {
		t.Errorf("conversation %v", kinds)
	}

	c := e.start("claude-code", "ramble")
	e.wait("some text", func() bool { return len(e.conversation(c).last(conversation.Assistant).Text) > 60 })
	e.post("/sessions/"+c+"/stop", nil, 200, nil)
	e.waitState(c, "cancelled")
	if a := e.conversation(c).last(conversation.Assistant); a.Status != conversation.Interrupted {
		t.Errorf("stopped answer: %s", a.Status)
	}
}

func TestConversationsAreSavedOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	root := newRoot(t, "10ms")
	e := open(t, testConfig(root), root)
	ask := func(word string) string {
		id := e.start("codex", "echo:"+word)
		e.wait(word, func() bool { return e.conversation(id).last(conversation.Assistant).Text == "You said "+word })
		return id
	}
	plain, kept := ask("ephemeral"), ask("chosen")
	e.post("/sessions/"+kept+"/conversation/saving", map[string]any{"save": true}, 200, nil)
	e.post("/preferences", map[string]any{"save_conversations": true}, 200, nil)
	byDefault := ask("automatic")
	if e.conversation(plain).Saved || !e.conversation(kept).Saved || !e.conversation(byDefault).Saved {
		t.Error("saved flags")
	}
	e.waitState(byDefault, "awaiting_input")
	e.close()

	e = open(t, testConfig(root), root)
	if n := len(e.conversation(plain).Items); n != 0 {
		t.Errorf("unsaved conversation survived with %d items", n)
	}
	for id, w := range map[string]string{kept: "chosen", byDefault: "automatic"} {
		if g := e.conversation(id); g.last(conversation.Assistant).Text != "You said "+w || g.last(conversation.User).Text != "echo:"+w {
			t.Errorf("%s not restored: %+v", w, g)
		}
	}
	if d := e.detail(plain); len(d.Tools) != 2 || len(d.Turns) != 1 {
		t.Error("session records must not depend on saved conversations")
	}
	e.post("/sessions/"+kept+"/conversation/saving", map[string]any{"save": false}, 200, nil)
	b, _ := os.ReadFile(testConfig(root).StateDir + "/conversations.db")
	if strings.Contains(string(b), "chosen") {
		t.Error("deleted conversation is still in the file")
	}
	for _, p := range []string{"/conversation", "/conversation/stream", "/files", "/files/diff?path=a"} {
		if code, _ := e.request("GET", "/sessions/nope"+p, nil, nil); code != 404 {
			t.Errorf("%s of an unknown session: %d", p, code)
		}
	}
}

func TestChangedFilesAreAttributedByEvidence(t *testing.T) {
	t.Parallel()
	e := start(t, "20ms")
	repo := e.root + "/repo"
	write := func(name, text string) {
		_ = os.MkdirAll(filepath.Dir(repo+"/"+name), 0o755)
		if err := os.WriteFile(repo+"/"+name, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files := func(id string) (map[string]supervisor.WorkspaceFile, supervisor.WorkspaceChanges) {
		var w supervisor.WorkspaceChanges
		if code, b := e.request("GET", "/sessions/"+id+"/files", nil, &w); code != 200 {
			t.Fatalf("files: %d %s", code, b)
		}
		out := map[string]supervisor.WorkspaceFile{}
		for _, f := range w.Files {
			out[f.Path] = f
		}
		return out, w
	}
	write("before.txt", "mine\n")

	// Declined: proposed, never applied.
	no := e.start("codex", "patch")
	p := e.approval(no)
	if f := e.conversation(no).last(conversation.ToolCall).Tool.Files; len(f) != 1 || f[0].State != conversation.Proposed {
		t.Errorf("while waiting: %+v", f)
	}
	if got, _ := files(no); len(got) != 1 || got["before.txt"].Origin != "before" {
		t.Errorf("a proposal must not look like a change: %+v", got)
	}
	e.decide(p, "decline", 200)
	e.waitState(no, "awaiting_input")
	if f := e.conversation(no).last(conversation.ToolCall).Tool.Files[0]; f.State != conversation.Declined {
		t.Errorf("declined: %+v", f)
	}

	yes := e.start("codex", "patch")
	e.decide(e.approval(yes), "approve_once", 200)
	e.waitState(yes, "awaiting_input")
	f := e.conversation(yes).last(conversation.ToolCall).Tool.Files[0]
	if f.State != conversation.Applied || f.Path != repo+"/src/date.js" || !strings.Contains(f.Diff, "+export const day = d => d.getUTCDay()") {
		t.Errorf("applied: %+v", f)
	}
	write("by-hand.txt", "typed by the user\n")
	write("before.txt", "edited again by someone\n")
	got, w := files(yes)
	for path, origin := range map[string]string{"src/date.js": "this_session", "by-hand.txt": "unattributed", "before.txt": "unattributed"} {
		if got[path].Origin != origin {
			t.Errorf("%s: %q, want %q", path, got[path].Origin, origin)
		}
	}
	if !w.Baseline || w.Workspace != repo {
		t.Errorf("%+v", w)
	}
	if got, _ := files(no); got["src/date.js"].Origin != "other_session" || !reflect.DeepEqual(got["src/date.js"].Sessions, []string{yes}) {
		t.Errorf("seen from the session that declined it: %+v", got["src/date.js"])
	}

	// A Claude edit of the same file makes two reporters.
	cl := e.startAs("claude-code", "look", "workspace_write")
	e.waitState(cl, "completed")
	if got, _ := files(cl); got["src/date.js"].Origin != "several" {
		t.Errorf("two reporters: %+v", got["src/date.js"])
	}
	var d struct{ Diff string }
	e.request("GET", "/sessions/"+cl+"/files/diff?path="+url.QueryEscape("by-hand.txt"), nil, &d)
	if d.Diff != "@@ -0,0 +1,1 @@\n+typed by the user\n" {
		t.Errorf("diff %q", d.Diff)
	}
	for _, bad := range []string{"../state/api-token", "/etc/passwd", ".git/config", ""} {
		if code, b := e.request("GET", "/sessions/"+cl+"/files/diff?path="+url.QueryEscape(bad), nil, nil); code != 409 {
			t.Errorf("%q: %d %s", bad, code, b)
		}
	}
}

func TestClaudeCommandsRunOnlyWhenApproved(t *testing.T) {
	t.Parallel()
	ran := func(e *env) string { b, _ := os.ReadFile(e.root + "/repo/ran.txt"); return string(b) }
	last := func(e *env, id string) toolView { d := e.detail(id); return d.Tools[len(d.Tools)-1] }

	e := start(t, "20ms")
	id := e.startAs("claude-code", "command", "unrestricted_commands")
	p := e.approval(id)
	if p.Scope.Command != "npm test -- --run" || p.Scope.Isolation != "none" || p.Scope.CWD != e.root+"/repo" || p.Scope.Reason != "Run the unit tests" {
		t.Errorf("scope %+v", p.Scope)
	}
	if s := e.conversation(id).last(conversation.ToolCall).Tool.Status; s != "waiting" {
		t.Errorf("a command nobody approved is shown as %s", s)
	}
	if s := e.detail(id).Session.State; s != "awaiting_approval" || ran(e) != "" {
		t.Errorf("state %s, ran %q", s, ran(e))
	}
	e.post("/approvals/"+p.ID, map[string]any{"digest": strings.Repeat("0", 64), "decision": "approve_once"}, 409, nil)
	e.decide(p, "decline", 200)
	e.decide(p, "approve_once", 409)
	d := e.waitState(id, "completed")
	if ran(e) != "" || last(e, id).Status != "denied" || e.conversation(id).last(conversation.ToolCall).Tool.Status != "denied" {
		t.Errorf("declined command: ran %q, %+v", ran(e), last(e, id))
	}
	for _, ev := range d.Events {
		if strings.HasPrefix(ev.Type, "approval.") && strings.Contains(string(ev.Payload), "npm") {
			t.Errorf("approval event stores the command: %s", ev.Payload)
		}
	}

	id = e.startAs("claude-code", "command", "unrestricted_commands")
	p = e.approval(id)
	e.decide(p, "approve_once", 200)
	e.decide(p, "approve_once", 409)
	d = e.waitState(id, "completed")
	if ran(e) != "npm test -- --run" || last(e, id).Status != "succeeded" || d.count("approval.decided") != 1 {
		t.Errorf("approved command: ran %q, %+v", ran(e), last(e, id))
	}
	_ = os.Remove(e.root + "/repo/ran.txt")

	// Never offered to a person: background commands, and any command in a read-only session.
	for _, c := range [][2]string{{"background", "unrestricted_commands"}, {"command", "read_only"}, {"command", "workspace_write"}} {
		id = e.startAs("claude-code", c[0], c[1])
		e.waitState(id, "completed")
		if ran(e) != "" || len(e.overview().Approvals) != 0 {
			t.Errorf("%v: ran %q", c, ran(e))
		}
	}

	// Stopping the session withdraws the request.
	id = e.startAs("claude-code", "command", "unrestricted_commands")
	p = e.approval(id)
	e.post("/sessions/"+id+"/stop", nil, 200, nil)
	e.waitState(id, "cancelled")
	e.decide(p, "approve_once", 409)

	root := newRoot(t, "20ms")
	cfg := testConfig(root)
	cfg.ApprovalTimeout = time.Second
	x := open(t, cfg, root)
	id = x.startAs("claude-code", "command", "unrestricted_commands")
	x.waitState(id, "completed")
	if ran(x) != "" || last(x, id).Status != "denied" {
		t.Errorf("expired request: ran %q", ran(x))
	}
}

// If the supervisor dies while a command waits, the command must not run.
func TestWaitingCommandIsBlockedWhenSupervisorDies(t *testing.T) {
	t.Parallel()
	root := newRoot(t, "20ms")
	self, _ := os.Executable()
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), "TEST_ROLE=serve", "TEST_ROOT="+root, "TEST_PROMPT=command", "TEST_ACCESS=unrestricted_commands")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	state := testConfig(root).StateDir
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no request")
		}
		// "run" appears once the supervisor has finished creating the database. Opening it earlier would
		// race with that.
		if _, err := os.Stat(state + "/run"); err != nil {
			continue
		}
		db, err := store.Open(context.Background(), state+"/supervisor.db")
		if err != nil {
			continue
		}
		asked, _ := db.ListUndecidedApprovals(context.Background())
		_ = db.Close()
		n := 0
		for _, a := range asked {
			if a.Provider == supervisor.Claude {
				n++
			}
		}
		if n == 1 {
			break
		}
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	e := open(t, testConfig(root), root)
	time.Sleep(700 * time.Millisecond) // time enough for the abandoned agent to act
	if b, err := os.ReadFile(root + "/repo/ran.txt"); err == nil {
		t.Errorf("the command ran: %q", b)
	}
	if len(e.overview().Approvals) != 0 {
		t.Error("the old request can still be approved")
	}
}

func TestInterruptedCommandIsShownRunningUntilStopEndsIt(t *testing.T) {
	t.Parallel()
	e := start(t, "30ms")
	id := e.start("codex", "slow")
	running := func() []string {
		var d struct {
			Running []string `json:"running_commands"`
		}
		e.request("GET", "/sessions/"+id, nil, &d)
		return d.Running
	}
	e.wait("a running command", func() bool { return reflect.DeepEqual(running(), []string{"sleep"}) })
	e.post("/sessions/"+id+"/interrupt", nil, 200, nil)
	d := e.waitState(id, "interrupted")
	if !reflect.DeepEqual(running(), []string{"sleep"}) || d.Tools[len(d.Tools)-1].Status != "unknown" {
		t.Errorf("after the interrupt: running %v, tool %+v", running(), d.Tools[len(d.Tools)-1])
	}
	pid := d.Session.Live.PID
	out, _ := exec.Command("pgrep", "-P", fmtInt(pid), "sleep").Output()
	e.post("/sessions/"+id+"/stop", nil, 200, nil)
	e.wait("cleanup report", func() bool { return e.detail(id).count("process.cleanup") == 1 })
	for _, ev := range e.detail(id).Events {
		if ev.Type == "process.cleanup" && string(ev.Payload) != `{"ended_leftovers":1,"still_running":[]}` {
			t.Errorf("cleanup: %s", ev.Payload)
		}
	}
	var child int
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(out))), &child); err != nil {
		t.Fatalf("fixture: %q", out)
	}
	if syscall.Kill(child, 0) == nil {
		t.Error("the command is still running")
	}
}

func fmtInt(n int) string { b, _ := json.Marshal(n); return string(b) }
