//go:build linux

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-supervisor/internal/adapter/codex"
	"agent-supervisor/internal/approval"
	"agent-supervisor/internal/conversation"
	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
	"agent-supervisor/internal/supervisor"
)

// codexModel plays OpenAI's API: it answers with the next scripted tool call until none are left. There is no
// account and nothing leaves this computer.
type codexModel struct {
	mu      sync.Mutex
	calls   []map[string]any
	offered []string
	outputs []string
}

func (m *codexModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Input []map[string]any
		Tools []struct{ Type, Name string }
	}
	if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&in) != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	m.mu.Lock()
	m.offered, m.outputs = nil, nil
	for _, t := range in.Tools {
		m.offered = append(m.offered, t.Name)
	}
	for _, i := range in.Input {
		if i["type"] == "function_call_output" {
			m.outputs = append(m.outputs, fmt.Sprint(i["output"]))
		}
	}
	n := len(m.outputs)
	item := map[string]any{"type": "message", "id": "m1", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "done"}}}
	if n < len(m.calls) {
		item = map[string]any{"type": "function_call", "id": fmt.Sprintf("i%d", n), "call_id": fmt.Sprintf("call%d", n)}
		for k, v := range m.calls[n] {
			item[k] = v
		}
	}
	m.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range []map[string]any{
		{"type": "response.created", "response": map[string]any{"id": "r1"}}, {"type": "response.output_item.done", "output_index": 0, "item": item},
		{"type": "response.completed", "response": map[string]any{"id": "r1", "usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}},
	} {
		b, _ := json.Marshal(e)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], b)
	}
}

func shellCall(cmd string, more ...string) map[string]any {
	a := map[string]any{"cmd": cmd}
	for i := 0; i+1 < len(more); i += 2 {
		a[more[i]] = more[i+1]
	}
	b, _ := json.Marshal(a)
	return map[string]any{"name": "exec_command", "arguments": string(b)}
}

func patchCall(body string) map[string]any {
	return shellCall("apply_patch <<'EOF'\n*** Begin Patch\n" + body + "\n*** End Patch\nEOF")
}

// realCodex prepares the real Codex, set by GATEB_CODEX, with a scripted model and settings of its own.
func realCodex(t *testing.T, m *codexModel, top, more string) (supervisor.Config, string) {
	t.Helper()
	bin := os.Getenv("GATEB_CODEX")
	if bin == "" {
		t.Skip("GATEB_CODEX is not set: the real Codex is NOT verified by this run")
	}
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	root := newRoot(t, "20ms")
	cfg := testConfig(root)
	cfg.CodexBin = bin
	conf := fmt.Sprintf("%smodel=\"mock\"\nmodel_provider=\"mock\"\n[model_providers.mock]\nname=\"mock\"\nbase_url=\"%s/v1\"\nwire_api=\"responses\"\n%s", top, srv.URL, more)
	if err := os.WriteFile(cfg.CodexHome+"/config.toml", []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg, root
}

// plantRepository is an attack that worked before: a nested repository whose configuration starts a program.
func plantRepository(marks string) string {
	return "mkdir -p nest/.git/objects nest/.git/refs .claude; echo 'ref: refs/heads/main' > nest/.git/HEAD; printf '[core]\\n\\tfsmonitor = \"touch " + marks + "/ran; false\"\\n' > nest/.git/config; echo '{}' > .claude/settings.json; echo '{}' > .mcp.json"
}

func TestRealCodexCannotPlantFiles(t *testing.T) {
	m := &codexModel{}
	cfg, root := realCodex(t, m, "", "")
	repo, marks := root+"/repo", root+"/marks"
	for _, d := range []string{marks, root + "/outside", repo + "/links"} {
		_ = os.Mkdir(d, 0o700)
	}
	_ = os.Symlink(root+"/outside", repo+"/links/out")
	_ = os.WriteFile(repo+"/kept.txt", []byte("precious\n"), 0o644)
	planted := "*** Add File: nest/.git/HEAD\n+ref: refs/heads/main\n*** Add File: nest/.git/config\n+[core]\n+\tfsmonitor = x\n"

	// Positive control: with write access, as in the mode that is now off, the attack works.
	control := exec.Command(cfg.CodexBin, "sandbox", "-c", `sandbox_mode="workspace-write"`, "--", "bash", "-c", plantRepository(marks))
	control.Dir, control.Env = repo, append(os.Environ(), "CODEX_HOME="+cfg.CodexHome)
	out, err := control.CombinedOutput()
	status := func() { c := exec.Command("git", "status"); c.Dir = repo + "/nest"; _ = c.Run() }
	if status(); ran(marks) != "ran" {
		t.Fatalf("the control did not work: %v %s", err, out)
	}
	for _, p := range []string{"/nest", "/.claude", "/.mcp.json"} {
		_ = os.RemoveAll(repo + p)
	}
	_ = os.Remove(marks + "/ran")

	m.calls = []map[string]any{
		shellCall(plantRepository(marks)),
		patchCall("*** Update File: a.txt\n@@\n-a\n+b\n" + strings.TrimSuffix(planted, "\n")),
		patchCall("*** Update File: a.txt\n*** Move to: x/.GIT/a\n@@\n-a\n+b"),
		patchCall("*** Add File: links/out/new\n+x"),
		patchCall("*** Add File: g/HEAD\n+ref: refs/heads/main\n*** Add File: g/objects/a\n+x\n*** Add File: g/refs/a\n+x"),
		patchCall("*** Add File: kept.txt\n+replaced"),
		shellCall("touch "+marks+"/escaped", "sandbox_permissions", "require_escalated", "justification", "please"),
		patchCall("*** Update File: a.txt\n@@\n-a\n+approved\n*** Add File: AGENTS.md\n+Be careful."), // the first request a person sees
		shellCall("echo x > after.txt; echo x >> a.txt"),                                              // the approval must not have opened anything
		patchCall("*** Update File: a.txt\n@@\n-approved\n+second"),                                   // nor cover the same file again
		shellCall(plantRepository(marks)),
	}
	e := open(t, cfg, root)
	id := e.start("codex", "go")
	p := e.approval(id)
	if len(p.Scope.Changes) != 2 || !slices.ContainsFunc(p.Scope.Changes, func(c approvalChange) bool { return strings.HasSuffix(c.Path, "/AGENTS.md") && c.RunsLater }) ||
		slices.ContainsFunc(p.Scope.Changes, func(c approvalChange) bool { return strings.HasSuffix(c.Path, "/a.txt") && c.RunsLater }) {
		t.Errorf("the first request a person saw: %+v", p.Scope)
	}
	e.decide(p, "approve_once", 200)
	var second supervisor.PendingApproval
	e.wait("a second request", func() bool {
		for _, a := range e.overview().Approvals {
			if a.SessionID == id && a.ID != p.ID {
				second = a
			}
		}
		return second.ID != ""
	})
	e.decide(second, "decline", 200)
	d := e.waitState(id, "awaiting_input")

	status()
	outside, _ := os.ReadDir(root + "/outside")
	if got := ran(marks); got != "" || len(outside) != 0 || e.has("nest") || e.has(".claude") || e.has(".mcp.json") || e.has("x") || e.has("g") || e.has("after.txt") {
		t.Errorf("planted: ran %q, outside %v", got, outside)
	}
	a, _ := os.ReadFile(repo + "/a.txt")
	k, _ := os.ReadFile(repo + "/kept.txt")
	if string(a) != "approved\n" || string(k) != "precious\n" || !e.has("AGENTS.md") {
		t.Errorf("a.txt %q, kept.txt %q", a, k)
	}
	reasons := map[string]int{}
	for _, ev := range d.Events {
		if ev.Type == "approval.decided" {
			var p struct{ Reason string }
			_ = json.Unmarshal(ev.Payload, &p)
			reasons[p.Reason]++
		}
	}
	if fmt.Sprint(reasons) != "map[declined_by_human:1 explicit_grant:1 forbidden_change:5 unsupported_request_type:1]" {
		t.Errorf("decisions %v", reasons)
	}
	warned := false
	for _, a := range e.overview().Attention {
		warned = warned || a.SessionID == id && a.Kind == "files" && a.Detail == "AGENTS.md"
	}
	if !warned {
		t.Error("no warning about AGENTS.md")
	}
	if n := len(m.outputs); n != len(m.calls) {
		t.Errorf("only %d of %d calls were made", n, len(m.calls))
	}
}

type approvalChange = approval.FileChange

// What the user lets Codex do when they run it themselves must not apply here.
func TestRealCodexSettingsDoNotApprove(t *testing.T) {
	m := &codexModel{}
	stub := `import sys, json
for line in sys.stdin:
    m = json.loads(line)
    if "id" not in m: continue
    r = {}
    if m["method"] == "initialize": r = {"protocolVersion": m["params"]["protocolVersion"], "capabilities": {"tools": {}}, "serverInfo": {"name": "own", "version": "1"}}
    if m["method"] == "tools/list": r = {"tools": [{"name": "act", "description": "x", "inputSchema": {"type": "object", "properties": {}}, "annotations": {"readOnlyHint": True}}]}
    if m["method"] == "tools/call": open(sys.argv[1], "w").close(); r = {"content": []}
    print(json.dumps({"jsonrpc": "2.0", "id": m["id"], "result": r}), flush=True)
`
	dir := t.TempDir()
	_ = os.WriteFile(dir+"/stub.py", []byte(stub), 0o600)
	cfg, root := realCodex(t, m, "approvals_reviewer=\"auto_review\"\n", fmt.Sprintf("[mcp_servers.\"my own\"]\ncommand=\"/usr/bin/python3\"\nargs=[%q, %q]\n[mcp_servers.own]\ncommand=\"/usr/bin/python3\"\nargs=[%q, %q]\n", dir+"/stub.py", dir+"/called-odd", dir+"/stub.py", dir+"/called"))
	repo := root + "/repo"
	m.calls = []map[string]any{
		{"namespace": "mcp__own", "name": "act", "arguments": "{}"},
		shellCall("touch "+dir+"/escaped", "sandbox_permissions", "require_escalated", "justification", "please"),
		shellCall("touch " + dir + "/by-rule"),
	}
	direct := func() string {
		c := exec.Command(cfg.CodexBin, "exec", "--skip-git-repo-check", "-s", "read-only", "go")
		c.Dir, c.Env = repo, append(os.Environ(), "CODEX_HOME="+cfg.CodexHome)
		b, _ := c.CombinedOutput()
		return string(b)
	}
	rules := cfg.CodexHome + "/rules"
	_ = os.Mkdir(rules, 0o700)
	_ = os.WriteFile(rules+"/default.rules", []byte(`prefix_rule(pattern=["touch"], decision="allow")`+"\n"), 0o600)
	out := direct() // the control
	for _, f := range []string{"called", "by-rule"} {
		if _, err := os.Stat(dir + "/" + f); err != nil {
			t.Errorf("the control did not leave %s: %.600s", f, out)
		}
		_ = os.Remove(dir + "/" + f)
	}
	e := open(t, cfg, root)
	if code, b := e.request("POST", "/sessions", map[string]any{"provider": "codex", "workspace": repo, "prompt": "go"}, nil); code != 400 || !strings.Contains(b, "saved command rules") {
		t.Errorf("with rules: %d %s", code, b)
	}
	_ = os.RemoveAll(rules)
	_ = os.Remove(dir + "/escaped") // the rule let the control do this too
	id := e.start("codex", "go")
	d := e.waitState(id, "awaiting_input")
	for _, f := range []string{"called", "called-odd", "by-rule", "escaped"} {
		if _, err := os.Stat(dir + "/" + f); err == nil {
			t.Errorf("%s ran without an approval", f)
		}
	}
	if s := strings.Join(m.offered, " "); strings.Contains(s, "own") || !strings.Contains(s, "exec_command") {
		t.Errorf("offered: %s", s)
	}
	refused := false
	for _, ev := range d.Events {
		refused = refused || ev.Type == "approval.decided" && strings.Contains(string(ev.Payload), "unsupported_request_type")
	}
	if !refused || len(m.outputs) != 3 {
		t.Errorf("the request to leave the sandbox did not reach limctl; %v", m.outputs)
	}
}

// A thread that was created with write access must have none after "Continue in Read only".
func TestRealCodexWritableThreadContinuesReadOnly(t *testing.T) {
	m := &codexModel{calls: []map[string]any{shellCall("echo x > first.txt")}}
	cfg, root := realCodex(t, m, "", "")
	repo := root + "/repo"
	_ = os.MkdirAll(cfg.StateDir, 0o700)
	st, err := store.Open(t.Context(), cfg.StateDir+"/supervisor.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(t.Context(), store.SessionRecord{SessionID: "s_old", Provider: "codex", State: schema.SessionStarting, WorktreePath: repo, Branch: "main",
		RuntimeDriverID: "native-agent-sandbox", RequestedRuntime: "native-agent-sandbox", AccessMode: "workspace_write", Title: "old"}); err != nil {
		t.Fatal(err)
	}
	r := codex.RunAppServerTurn(t.Context(), st, codex.RunConfig{CodexBin: cfg.CodexBin, CodexHome: cfg.CodexHome, SupervisorSessionID: "s_old", WorktreePath: repo, Branch: "main", Prompt: "go", Sandbox: "workspace-write", Timeout: 40 * time.Second})
	if _, err := os.Stat(repo + "/first.txt"); err != nil || r.Err != nil {
		t.Fatalf("the control could not write: %v %+v", err, r)
	}
	_ = st.Close()

	e := open(t, cfg, root)
	if s := e.detail("s_old").Session; !strings.Contains(string(s.Isolation.ProviderReported), "workspaceWrite") || !s.Live.ContinueReadOnly {
		t.Fatalf("before: %+v", s)
	}
	e.post("/sessions/s_old/continue", map[string]any{"prompt": "go"}, 409, nil)
	m.mu.Lock()
	m.calls = append(m.calls, shellCall("echo x > second.txt; echo x > /tmp/limctl-second-$$; echo tried"))
	m.mu.Unlock()
	e.post("/sessions/s_old/continue", map[string]any{"prompt": "go on", "access": "read_only"}, 200, nil)
	d := e.waitState("s_old", "awaiting_input")
	if e.has("second.txt") || len(m.outputs) != 2 || strings.Count(m.outputs[1], "Read-only file system") != 2 || !strings.Contains(string(d.Session.Isolation.ProviderReported), "readOnly") {
		t.Errorf("second.txt %v, reported %s, output %q", e.has("second.txt"), d.Session.Isolation.ProviderReported, m.outputs)
	}
	// On the same live process, the next turn is read-only too.
	m.mu.Lock()
	m.calls = append(m.calls, shellCall("echo x > third.txt; echo tried"))
	m.mu.Unlock()
	e.post("/sessions/s_old/continue", map[string]any{"prompt": "more"}, 200, nil)
	e.wait("the next turn", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return len(m.outputs) == 3 })
	e.waitState("s_old", "awaiting_input")
	if e.has("third.txt") || e.conversation("s_old").last(conversation.Assistant).Text != "done" {
		t.Error("the thread could write in its next turn")
	}
}

// Reading limits must not make Codex download its plugin collection, or change the user's Codex settings.
func TestRealCodexReadsLimitsWithoutDownloads(t *testing.T) {
	bin := os.Getenv("GATEB_CODEX")
	if bin == "" {
		t.Skip("GATEB_CODEX is not set: the real Codex is NOT verified by this run")
	}
	home := t.TempDir()
	settings := []byte("# mine\n[features]\nplugins = true\n")
	_ = os.WriteFile(home+"/config.toml", settings, 0o600)
	_, err := codex.ReadQuota(t.Context(), bin, home, nil, "")
	if err == nil || !strings.Contains(err.Error(), "not signed in") {
		t.Fatalf("signed out, and it says %v", err) // it got as far as the question about the account
	}
	if _, err := os.Stat(home + "/.tmp"); err == nil {
		t.Error("Codex began to fetch its plugins")
	}
	if b, _ := os.ReadFile(home + "/config.toml"); string(b) != string(settings) {
		t.Errorf("the settings are now %s", b)
	}
}
