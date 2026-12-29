package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"agent-supervisor/internal/approval"
	"agent-supervisor/internal/config"
	"agent-supervisor/internal/conversation"
	"agent-supervisor/internal/guard"
	"agent-supervisor/internal/ipc"
	"agent-supervisor/internal/mcpcmd"
	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/replay"
	"agent-supervisor/internal/runtime"
	"agent-supervisor/internal/schema"
)

// Sandbox says whether approved commands can be isolated on this computer.
type Sandbox struct {
	Available  bool     `json:"available"`
	Problem    string   `json:"problem,omitempty"`
	Runtime    string   `json:"runtime"`
	Toolchains []string `json:"toolchains"`
	Limits     string   `json:"limits,omitempty"` // why memory and processes are not limited; empty if they are
}

// newCommandDriver names what a workspace or toolchain may never expose.
func newCommandDriver(cfg Config) runtime.CommandDriver {
	d := runtime.CommandDriver{Path: cfg.Bwrap, Toolchains: cfg.Toolchains}
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	d.Protected = []string{real(cfg.StateDir)}
	d.Layers = filepath.Join(real(cfg.StateDir), "layers")
	d.Private = []string{real(filepath.Join(cfg.StateDir, "run"))}
	if home, err := os.UserHomeDir(); err == nil {
		d.Protected = append(d.Protected, real(home))
		for _, n := range []string{".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker", ".claude", ".codex", ".gemini", ".config/gh", ".config/gcloud"} {
			d.Private = append(d.Private, real(filepath.Join(home, n)))
		}
	}
	if p, err := config.DefaultPath(); err == nil {
		d.Private = append(d.Private, real(filepath.Dir(p)))
	}
	for _, p := range []string{cfg.CodexHome, os.Getenv("CLAUDE_CONFIG_DIR")} {
		if p != "" {
			d.Private = append(d.Private, real(p))
		}
	}
	return d
}

// probeSandbox builds a real sandbox around an empty repository. Finding the program is not enough: the
// kernel or a security module may refuse it.
func (s *Supervisor) probeSandbox() Sandbox {
	st := Sandbox{Runtime: runtime.CommandDriverID, Toolchains: append([]string{}, s.cfg.Toolchains...)}
	dir := filepath.Join(s.cfg.StateDir, "sandbox-check")
	if err := errors.Join(os.MkdirAll(filepath.Join(dir, ".git"), 0o700), os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/none\n"), 0o600)); err != nil {
		st.Problem = err.Error()
		return st
	}
	if err := runtime.DefaultLimits.Check(s.ctx); err != nil {
		st.Limits = err.Error()
	} else {
		s.commands.Limits = runtime.DefaultLimits
	}
	if err := s.trySandbox(dir); err != nil {
		st.Problem = err.Error()
		return st
	}
	st.Available = true
	return st
}

// trySandbox runs `true` in the workspace's sandbox.
func (s *Supervisor) trySandbox(workspace string) error {
	ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	defer cancel()
	c, err := s.commands.Shell(ctx, workspace, "true")
	if err != nil {
		return err
	}
	var out tail
	c.Stdout, c.Stderr, c.WaitDelay = &out, &out, 2*time.Second
	if err := c.Start(); err != nil {
		_ = c.Layer.Discard()
		return err
	}
	defer func() { _ = c.Layer.Discard() }()
	began := c.Began()
	if err := c.Wait(); err != nil || !began {
		why := strings.TrimSpace(out.String())
		if ctx.Err() != nil {
			why = "it took longer than 20 seconds"
		} else if why == "" {
			why = fmt.Sprint(err)
		}
		return fmt.Errorf("the sandbox could not start: %s", redact.TruncateSummary(why, 200))
	}
	return nil
}

// Sandbox reports the result of the check made at startup.
func (s *Supervisor) Sandbox() Sandbox { return s.sandbox }

// policy is what an approval of a command covers besides the command. It is shown, it is part of the
// request's digest, and it is computed again just before the command runs.
func (s *Supervisor) policy(workspace string, seconds int) (map[string]any, error) {
	ws, err := s.commands.CheckWorkspace(workspace)
	if err != nil {
		return nil, err
	}
	tools := []any{}
	for _, t := range s.commands.Toolchains {
		p, err := s.commands.CheckToolchain(t)
		if err != nil {
			return nil, err
		}
		tools = append(tools, p)
	}
	return map[string]any{"runtime": s.commands.ID(), "workspace": ws, "network": "none", "git": "read_only", "toolchains": tools, "seconds": float64(seconds),
		"memory_mb": float64(s.commands.Limits.MemoryMB), "processes": float64(s.commands.Limits.Processes)}, nil
}

// announce remembers a call that Claude Code's hook reported, until the same call arrives to be run.
func (r *runScope) announce(id string, payload map[string]any, input json.RawMessage) bool {
	var in map[string]any
	if id == "" || json.Unmarshal(input, &in) != nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.announced == nil {
		r.announced = map[string]announcement{}
	}
	if _, twice := r.announced[id]; twice || len(r.announced) > 1000 {
		return false
	}
	r.announced[id] = announcement{payload: payload, input: in}
	return true
}

// claim returns the announcement for a call and spends it. It stays in the table, so the same ID can be
// neither announced nor claimed again.
func (r *runScope) claim(id string, input map[string]any) (map[string]any, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.announced[id]
	if !ok || a.spent || !reflect.DeepEqual(a.input, input) {
		return nil, false
	}
	r.announced[id] = announcement{spent: true}
	return a.payload, true
}

type announcement struct {
	payload, input map[string]any
	spent          bool
}

// runCommand has one command approved and then runs it, in the sandbox or not at all. Approval and
// execution are one operation on one request held in memory: there is no ticket that could be reused, and
// ending the session or losing the caller withdraws it at any point.
func (s *Supervisor) runCommand(ctx context.Context, env ipc.HookEnvelope) ipc.RunResult {
	refuse := func(why string) ipc.RunResult { return ipc.RunResult{Text: "Not run: " + why, Failed: true} }
	id := env.SupervisorSessionID
	s.mu.Lock()
	rctx, known := s.hookCtx[id]
	run, active := s.runCtx[id]
	s.mu.Unlock()
	if !known || !active {
		return refuse("the supervisor does not know this session.")
	}
	rec, err := s.Store.GetSession(ctx, id)
	if err != nil || rec.AccessMode != IsolatedCommands {
		return refuse("this session may not run commands.")
	}
	var params map[string]any
	toolID, _ := env.Payload["tool_use_id"].(string)
	if json.Unmarshal(env.ToolInput, &params) != nil {
		return refuse("the command could not be read.")
	}
	if !run.toolsOK(ctx) {
		return refuse("this session's tools have not been checked.")
	}
	payload, ok := run.claim(toolID, params)
	if !ok {
		return refuse("this call was not announced, or was already handled.")
	}
	seconds := mcpcmd.DefaultSeconds
	if v, given := params["timeout_seconds"]; given {
		f, ok := v.(float64)
		if !ok || f != float64(int(f)) || f < 1 || f > mcpcmd.MaxSeconds {
			return refuse(fmt.Sprintf("timeout_seconds must be a whole number from 1 to %d.", mcpcmd.MaxSeconds))
		}
		seconds = int(f)
	}
	policy, err := s.policy(rec.WorktreePath, seconds)
	if err != nil {
		return refuse(err.Error() + ".")
	}

	turn, _ := payload["prompt_id"].(string)
	session, _ := payload["session_id"].(string)
	req := approval.Request{
		SupervisorSessionID: id, Provider: Claude, Key: fmt.Sprintf("%d:%s", run.launch, toolID), Method: "run:isolated",
		ActionType: approval.ActionCommand, Approvable: true, ProviderSessionID: session, ProviderTurnID: turn, ItemID: toolID,
		Params: params, Context: map[string]any{"cwd": policy["workspace"], "policy": policy},
	}
	if req.Digest, err = approval.Digest(id, req.Key, req.Method, req.Params, req.Context); err != nil {
		return refuse("the command could not be read.")
	}
	ctx, cancel := context.WithCancel(ctx) // ends when the caller goes away, the session ends, or we shut down
	defer cancel()
	defer context.AfterFunc(run.ctx, cancel)()
	asked := time.Now()
	reason := s.askPerson(ctx, req)
	waited := time.Since(asked)
	if reason != "" {
		s.recordDenied(req, replay.RunTool, reason, waited)
		return refuse(denials(reason, req))
	}

	// Nothing may have changed since the person looked.
	now, err := s.policy(rec.WorktreePath, seconds)
	if err != nil || !reflect.DeepEqual(now, policy) || ctx.Err() != nil {
		s.recordDenied(req, replay.RunTool, "policy_changed_or_withdrawn", waited)
		return refuse("the session or its workspace changed after the approval.")
	}
	command, _ := params["command"].(string)
	limited, stop := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
	defer stop()
	cmd, err := s.commands.Shell(limited, policy["workspace"].(string), command)
	var out tail
	if err == nil {
		defer func() { _ = cmd.Layer.Discard() }()
		cmd.Stdout, cmd.Stderr, cmd.WaitDelay = &out, &out, 2*time.Second
		err = cmd.Start()
	}
	if err == nil && !cmd.Began() {
		_ = cmd.Wait()
		err = errors.New(redact.TruncateSummary(strings.TrimSpace(out.String()), 200))
	}
	if err != nil {
		s.recordDenied(req, replay.RunTool, "sandbox_unavailable", waited)
		return refuse("the sandbox could not start, and there is no other way to run it. " + err.Error())
	}
	began := time.Now()
	for _, ev := range replay.MapClaudeHookEnvelope(rctx, "PreToolUse", payload, began.UTC()) {
		_, _ = s.Store.IngestEvent(context.Background(), ev)
	}
	s.Conversations.For(id).SetToolStatus("claude:"+toolID, "running")
	_ = cmd.Wait()
	took, code := time.Since(began), cmd.ProcessState.ExitCode()

	status, first := schema.ToolStatusSucceeded, fmt.Sprintf("Exit code %d after %.1f seconds.", code, took.Seconds())
	switch {
	case ctx.Err() != nil:
		status, first = schema.ToolStatusCancelled, "Stopped before it finished."
	case limited.Err() != nil:
		status, first = schema.ToolStatusFailed, fmt.Sprintf("Stopped: it ran longer than %d seconds.", seconds)
	case code != 0:
		status = schema.ToolStatusFailed
	}
	// A command that was cut short changes nothing: half of a change is rarely wanted.
	var kept runtime.Changes
	var later []string
	if ctx.Err() == nil && limited.Err() == nil {
		var err error
		if kept, err = cmd.Layer.Keep(copyOwner(id, toolID)); err != nil {
			s.cfg.Log.Error("keep the changes of a command", "session", id, "err", err)
			status, first = schema.ToolStatusFailed, first+" Not all of its changes could be kept."
		}
		for _, p := range kept.Written {
			if guard.Runs(p) {
				later = append(later, p)
			}
		}
		s.noteChanges(id, toolID, req.Key, kept, later)
	} else {
		first += " Nothing it changed was kept."
	}
	_, _ = s.Store.IngestEvent(context.Background(), schema.NormalizedEvent{
		DedupKey:            fmt.Sprintf("isolated_run:%s:%s", id, req.Key),
		SupervisorSessionID: id, Provider: Claude, ProviderSessionID: session, ProviderTurnID: turn, ProviderToolCallID: toolID,
		Channel: schema.ChannelSupervisor, Provenance: schema.ProvenanceEnforced, EventType: schema.EventToolCompleted,
		Tool: &schema.ToolPayload{ToolName: replay.RunTool, Category: "shell", Status: status, ExitCode: &code, DurationMS: ptr(took.Milliseconds()), ApprovalWaitMS: ptr(waited.Milliseconds())},
		Payload: map[string]any{"tool_name": replay.RunTool, "status": string(status), "exit_code": code, "duration_ms": took.Milliseconds(), "approval_wait_ms": waited.Milliseconds(), "runtime": s.commands.ID(),
			"files_written": len(kept.Written), "files_deleted": len(kept.Deleted), "files_not_kept": len(kept.Blocked) + len(kept.Skipped),
			"files_in_conflict": len(kept.Conflicts), "files_failed": len(kept.Failed)},
	})
	text := first + "\n" + out.String()
	if status != schema.ToolStatusSucceeded {
		text += "\n[This ran in a sandbox: no network, .git read-only, and nothing outside the workspace. If it needed one of those, it cannot work here.]"
	}
	if n := append(append([]string{}, kept.Blocked...), kept.Skipped...); len(n) > 0 {
		text += "\n[Not kept in the workspace, by policy: " + list(n, 10) + "]"
	}
	if len(kept.Conflicts) > 0 {
		text += "\n[Not applied, because these changed in the workspace while the command ran: " + list(kept.Conflicts, 100) +
			". The workspace keeps its own version of them, so it does not match what this command saw. Read them again before you go on. Do not overwrite them without asking the user.]"
	}
	if len(kept.Failed) > 0 {
		text += "\n[Not applied, because of an error: " + list(kept.Failed, 100) + "]"
	}
	return ipc.RunResult{Text: text, Failed: status != schema.ToolStatusSucceeded}
}

// list names up to most paths.
func list(paths []string, most int) string {
	if len(paths) > most {
		return strings.Join(paths[:most], ", ") + fmt.Sprintf(" and %d more", len(paths)-most)
	}
	return strings.Join(paths, ", ")
}

// noteChanges tells the person about files that run something later, and about files that were refused.
func (s *Supervisor) noteChanges(id, toolID, key string, kept runtime.Changes, later []string) {
	refused := append(append([]string{}, kept.Blocked...), kept.Skipped...)
	for _, n := range []conversation.Note{{Kind: "conflict", Paths: kept.Conflicts}, {Kind: "failed", Paths: kept.Failed}, {Kind: "runs_later", Paths: later}, {Kind: "not_kept", Paths: refused}} {
		kind, paths := n.Kind, n.Paths
		if len(paths) == 0 {
			continue
		}
		s.Conversations.For(id).Update("claude:"+toolID, conversation.ToolCall, func(i *conversation.Item) { i.Tool.Notes = append(i.Tool.Notes, n) })
		_, _ = s.Store.IngestEvent(context.Background(), schema.NormalizedEvent{
			DedupKey:            fmt.Sprintf("command_files:%s:%s:%s", id, key, kind),
			SupervisorSessionID: id, Provider: Claude, ProviderToolCallID: toolID,
			Channel: schema.ChannelSupervisor, Provenance: schema.ProvenanceEnforced, EventType: schema.EventWarningRaised,
			Payload: map[string]any{"severity": "warning", "code": "command_files_" + kind, "files": redact.TruncateSummary(list(paths, 10), 400), "count": len(paths)},
		})
	}
}

// copyOwner names the command that a copy belongs to, for the case that this process dies during the copy.
func copyOwner(session, tool string) string { return session + " " + tool }

// reportInterruptedCopies tells the person about commands whose changes an earlier supervisor was still
// copying when it died. Nothing is run or copied again: only the person knows what is wanted now.
func (s *Supervisor) reportInterruptedCopies() {
	found, err := runtime.RecoverLayers(s.commands.Layers)
	if err != nil {
		s.cfg.Log.Error("look at interrupted copies", "err", err)
	}
	for _, r := range found {
		id, tool, _ := strings.Cut(r.Owner, " ")
		s.cfg.Log.Error("a copy of a command's changes was interrupted", "session", id, "applied", len(r.Applied), "not_applied", len(r.NotApplied), "unclear", len(r.Unclear))
		var text strings.Builder
		fmt.Fprintf(&text, "agctl stopped while it was copying a command's changes into %s. The copy is incomplete, and it was not continued. The command was not run again.", r.Workspace)
		for _, part := range []struct {
			what  string
			paths []string
		}{{"Applied", r.Applied}, {"Not applied", r.NotApplied}, {"Not certain, please check", r.Unclear}} {
			if len(part.paths) > 0 {
				fmt.Fprintf(&text, " %s (%d): %s.", part.what, len(part.paths), list(part.paths, 60))
			}
		}
		if len(r.Applied)+len(r.NotApplied)+len(r.Unclear) > 200 {
			file := filepath.Join(s.cfg.StateDir, "interrupted-copies", fmt.Sprintf("%s-%d.json", id, time.Now().UnixNano()))
			b, _ := json.MarshalIndent(r, "", " ")
			if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, b, 0o600)); err != nil {
				s.cfg.Log.Error("write the list of an interrupted copy", "err", err)
			} else {
				fmt.Fprintf(&text, " The full list is in %s.", file)
			}
		}
		rec, err := s.Store.GetSession(s.ctx, id)
		if err != nil {
			s.cfg.Log.Error("an interrupted copy belongs to no known session", "text", text.String())
			continue
		}
		s.Conversations.For(id).Say("interrupted-copy:"+tool, conversation.Notice, text.String())
		_, err = s.Store.IngestEvent(s.ctx, schema.NormalizedEvent{
			DedupKey:            fmt.Sprintf("interrupted_copy:%s:%s", id, tool),
			SupervisorSessionID: id, Provider: rec.Provider, ProviderToolCallID: tool,
			Channel: schema.ChannelSupervisor, Provenance: schema.ProvenanceObserved, EventType: schema.EventWarningRaised,
			Payload: map[string]any{"severity": "error", "code": "command_copy_interrupted", "files": redact.TruncateSummary(text.String(), 8000),
				"applied": len(r.Applied), "not_applied": len(r.NotApplied), "unclear": len(r.Unclear)},
		})
		if err != nil {
			s.cfg.Log.Error("record an interrupted copy", "session", id, "err", err)
		}
	}
}

// toolsOK waits for Claude Code to report its tools and says whether they were the expected ones. The report
// comes before the first tool call, but over another connection.
func (r *runScope) toolsOK(ctx context.Context) bool {
	select {
	case <-r.checked:
		return r.refused == ""
	case <-r.ctx.Done():
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
	}
	return false
}

func ptr[T any](v T) *T { return &v }

// tail keeps the beginning and the end of a command's output.
type tail struct {
	head, end []byte
	dropped   int
}

const headBytes, endBytes = 20 << 10, 10 << 10

func (t *tail) Write(p []byte) (int, error) {
	n := len(p)
	if room := headBytes - len(t.head); room > 0 {
		k := min(room, len(p))
		t.head, p = append(t.head, p[:k]...), p[k:]
	}
	t.end = append(t.end, p...)
	if over := len(t.end) - endBytes; over > 0 {
		t.dropped += over
		t.end = append(t.end[:0], t.end[over:]...)
	}
	return n, nil
}

func (t *tail) String() string {
	mid := ""
	if t.dropped > 0 {
		mid = fmt.Sprintf("\n[... %d bytes left out ...]\n", t.dropped)
	}
	return approval.Printable(string(t.head) + mid + string(t.end))
}
