package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"agent-supervisor/internal/approval"
	"agent-supervisor/internal/conversation"
	"agent-supervisor/internal/guard"
	"agent-supervisor/internal/ipc"
	"agent-supervisor/internal/replay"
	"agent-supervisor/internal/schema"
)

// Claude Code asks its PreToolUse hook before every tool, and `limctl hook` asks here. File tools are
// left to Claude's --restricted mode, which confines them to the workspace. Commands need a person.
// Everything else is refused.
func (s *Supervisor) gate(ctx context.Context, env ipc.HookEnvelope) (ipc.Decision, string) {
	id := env.SupervisorSessionID
	s.mu.Lock()
	rctx, known := s.hookCtx[id]
	run, active := s.runCtx[id]
	s.mu.Unlock()
	if !known || !active {
		return ipc.Deny, "The supervisor does not know this session."
	}
	if !run.toolsOK(ctx) {
		return ipc.Deny, "This session's tools have not been checked."
	}
	var waited *int64
	started := func() { // the tool is about to run
		for _, ev := range replay.MapClaudeHookEnvelope(rctx, "PreToolUse", env.Payload, time.Now().UTC()) {
			if ev.Tool != nil {
				ev.Tool.ApprovalWaitMS = waited
			}
			_, _ = s.Store.IngestEvent(context.Background(), ev)
		}
	}
	tool, _ := env.Payload["tool_name"].(string)
	switch tool {
	case "Edit", "Write":
		input, _ := env.Payload["tool_input"].(map[string]any)
		path, _ := input["file_path"].(string)
		if path == "" || guard.Target(rctx.WorktreePath, path) {
			return ipc.Deny, "This file cannot be changed from here: programs on this computer run what it says without asking. That covers .git, .claude, .mcp.json, .codex and similar."
		}
		started()
		return ipc.Defer, ""
	case "Read", "Grep", "Glob":
		started()
		return ipc.Defer, ""
	case replay.RunTool:
		// Only noted here. The call itself goes to runCommand, which accepts nothing that was not noted.
		if rec, err := s.Store.GetSession(ctx, id); err != nil || rec.AccessMode != IsolatedCommands {
			return ipc.Deny, "This session may not run commands."
		}
		toolID, _ := env.Payload["tool_use_id"].(string)
		if !run.announce(toolID, env.Payload, env.ToolInput) {
			return ipc.Deny, "The command could not be read."
		}
		return ipc.Defer, ""
	case "Bash": // a shell on this computer, without a sandbox
		if rec, err := s.Store.GetSession(ctx, id); err != nil || rec.AccessMode != UnrestrictedCommands {
			return ipc.Deny, "This session has no unrestricted commands."
		}
	default:
		return ipc.Deny, "This tool is not available in this session."
	}

	str := func(k string) string { v, _ := env.Payload[k].(string); return v }
	req := approval.Request{
		SupervisorSessionID: id, Provider: Claude, Key: fmt.Sprintf("%d:%s", run.launch, str("tool_use_id")), Method: "PreToolUse:Bash",
		ActionType: approval.ActionCommand, Approvable: true,
		ProviderSessionID: str("session_id"), ProviderTurnID: str("prompt_id"), ItemID: str("tool_use_id"),
		Context: map[string]any{"cwd": env.Payload["cwd"]},
	}
	if json.Unmarshal(env.ToolInput, &req.Params) != nil || req.ItemID == "" {
		return ipc.Deny, "The command could not be read."
	}
	var err error
	if req.Digest, err = approval.Digest(id, req.Key, req.Method, req.Params, req.Context); err != nil {
		return ipc.Deny, "The command could not be read."
	}

	ctx, cancel := context.WithCancel(ctx) // ends when the supervisor shuts down or the session ends
	defer cancel()
	defer context.AfterFunc(run.ctx, cancel)()
	asked := time.Now()
	reason := s.askPerson(ctx, req)
	waited = ptr(time.Since(asked).Milliseconds())
	if reason != "" {
		s.recordDenied(req, tool, reason, time.Since(asked))
		return ipc.Deny, denials(reason, req)
	}
	s.Conversations.For(id).SetToolStatus("claude:"+req.ItemID, "running")
	started()
	return ipc.Allow, ""
}

// askPerson waits for a decision on a command of Claude Code. It returns "" only for an approval that was
// recorded; otherwise it returns the reason for refusing.
func (s *Supervisor) askPerson(ctx context.Context, req approval.Request) string {
	if _, err := approval.Describe(req); err != nil {
		req.Unrepresentable = err.Error()
	}
	id := req.SupervisorSessionID
	wait, cancel := context.WithTimeout(ctx, s.approvalTimeout())
	defer cancel()
	if req.Unrepresentable == "" {
		s.waiting(id, req.Key, true)
		s.Conversations.For(id).SetToolStatus("claude:"+req.ItemID, "waiting")
		defer s.waiting(id, req.Key, false)
	}
	d, err := approval.Resolve(wait, s.Store, s.broker, req)
	if err != nil {
		s.cfg.Log.Error("record approval decision", "session", id, "err", err)
	}
	if d.Allow {
		return ""
	}
	if d.Reason == "" {
		return "not_approved"
	}
	return d.Reason
}

// recordDenied notes that a command did not run.
func (s *Supervisor) recordDenied(req approval.Request, tool, reason string, waited time.Duration) {
	id := req.SupervisorSessionID
	_, _ = s.Store.IngestEvent(context.Background(), schema.NormalizedEvent{
		DedupKey:            fmt.Sprintf("gate_denied:%s:%s", id, req.Key),
		SupervisorSessionID: id, Provider: Claude, ProviderTurnID: req.ProviderTurnID, ProviderToolCallID: req.ItemID,
		Channel: schema.ChannelSupervisor, Provenance: schema.ProvenanceEnforced, EventType: schema.EventToolCompleted,
		Tool:    &schema.ToolPayload{ToolName: tool, Category: "shell", Status: schema.ToolStatusDenied, ApprovalWaitMS: ptr(waited.Milliseconds())},
		Payload: map[string]any{"status": string(schema.ToolStatusDenied), "reason": reason},
	})
	s.Conversations.For(id).Update("claude:"+req.ItemID, conversation.ToolCall, func(i *conversation.Item) { i.Tool.Status = string(schema.ToolStatusDenied) })
}

// denials tells the agent why, so that it does not try the same thing again.
func denials(reason string, req approval.Request) string {
	switch reason {
	case "declined_by_human":
		return "The user declined this command. Do not retry it."
	case "authorization_timed_out":
		return "Nobody approved this command in time."
	case "scope_not_representable":
		_, err := approval.Describe(req)
		return fmt.Sprintf("This command cannot be shown to the user for approval: %v.", err)
	}
	return "This command was not approved."
}

func (s *Supervisor) approvalTimeout() time.Duration {
	if s.cfg.ApprovalTimeout > 0 {
		return s.cfg.ApprovalTimeout
	}
	return 5 * time.Minute
}

// waiting keeps the session's state in step with its open requests. Claude may ask for several at once.
func (s *Supervisor) waiting(id, key string, begin bool) {
	s.mu.Lock()
	run := s.runCtx[id]
	if run == nil {
		s.mu.Unlock()
		return
	}
	if begin {
		run.asking++
	} else {
		run.asking--
	}
	n := run.asking
	s.mu.Unlock()
	to, phase := schema.SessionAwaitingApproval, "begin"
	if !begin {
		if n > 0 {
			return
		}
		to, phase = schema.SessionRunning, "end"
	}
	_, _ = s.Store.IngestEvent(context.Background(), schema.NormalizedEvent{
		DedupKey:            fmt.Sprintf("approval_wait:%s:%s:%s", id, key, phase),
		SupervisorSessionID: id, Provider: Claude, Channel: schema.ChannelSupervisor, Provenance: schema.ProvenanceInferred,
		EventType: schema.EventSessionStateChanged, Payload: map[string]any{"to_state": string(to)},
	})
}
