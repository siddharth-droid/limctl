package replay

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/schema"
)

// ClaudeStreamMapper maintains minimal per-session state while mapping live stream-json NDJSON lines.
// Uses the exact same allowlist normalization and deduplication semantics as offline replay.
type ClaudeStreamMapper struct {
	rctx              ReplayContext
	providerVersion   string
	currentModel      string
	providerSessionID string
	lineNum           int
}

func NewClaudeStreamMapper(rctx ReplayContext) *ClaudeStreamMapper {
	return &ClaudeStreamMapper{rctx: rctx}
}

func (m *ClaudeStreamMapper) ProviderSessionID() string { return m.providerSessionID }

func (m *ClaudeStreamMapper) MapLine(line string, now time.Time) []schema.NormalizedEvent {
	m.lineNum++
	line = strings.TrimSpace(line)
	if line == "" {
		return nil
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return nil
	}
	evType, _ := raw["type"].(string)
	subType, _ := raw["subtype"].(string)
	if sid, ok := raw["session_id"].(string); ok && sid != "" {
		m.providerSessionID = sid
	}
	evUUID, _ := raw["uuid"].(string)
	occurred := parseTimestampOr(raw["timestamp"], now.UTC())

	base := func(nt schema.EventType, dedup string) schema.NormalizedEvent {
		return schema.NormalizedEvent{
			SchemaVersion:       schema.SchemaVersionV1,
			DedupKey:            dedup,
			OccurredAtUTC:       occurred,
			SupervisorSessionID: m.rctx.SupervisorSessionID,
			Provider:            "claude-code",
			ProviderVersion:     m.providerVersion,
			AccountProfileID:    m.rctx.AccountProfileID,
			ProviderSessionID:   m.providerSessionID,
			ProviderEventID:     evUUID,
			RepoID:              m.rctx.RepoID,
			WorktreePath:        m.rctx.WorktreePath,
			Branch:              m.rctx.Branch,
			Channel:             schema.ChannelStreamJSON,
			Provenance:          schema.ProvenanceObserved,
			EventType:           nt,
		}
	}

	var out []schema.NormalizedEvent
	switch evType {
	case "system":
		if subType == "init" {
			m.providerVersion, _ = raw["claude_code_version"].(string)
			m.currentModel, _ = raw["model"].(string)
			ev := base(schema.EventSessionStateChanged, fmt.Sprintf("claude:%s:stream:init%s", m.providerSessionID, m.rctx.run()))
			ev.ProviderVersion = m.providerVersion
			ev.Payload = map[string]any{
				"to_state": string(schema.SessionRunning),
				"model":    m.currentModel,
				"reported_sandbox": map[string]any{
					"sandbox_enabled": raw["sandbox_enabled"],
					"permission_mode": raw["permissionMode"],
				},
			}
			ev.ProviderMeta = map[string]any{
				"api_key_source":      raw["apiKeySource"],
				"served_by_anthropic": raw["served_by_anthropic"],
			}
			out = append(out, ev)
		}
	case "assistant":
		msg, _ := raw["message"].(map[string]any)
		if msg == nil {
			return nil
		}
		msgID, _ := msg["id"].(string)
		if mdl, ok := msg["model"].(string); ok && mdl != "" {
			m.currentModel = mdl
		}
		if content, ok := msg["content"].([]any); ok {
			for _, item := range content {
				blk, _ := item.(map[string]any)
				if blk == nil || blk["type"] != "tool_use" {
					continue
				}
				toolCallID, _ := blk["id"].(string)
				toolName, _ := blk["name"].(string)
				inputMap, _ := blk["input"].(map[string]any)
				summary, cat, fp := summarizeClaudeTool(toolName, inputMap)
				ev := base(schema.EventToolRequested, fmt.Sprintf("claude:%s:stream:tool:%s:requested", m.providerSessionID, toolCallID))
				ev.ProviderToolCallID = toolCallID
				ev.Tool = &schema.ToolPayload{
					ToolName:    toolName,
					Category:    cat,
					Summary:     summary,
					Fingerprint: fp,
					Status:      schema.ToolStatusRequested,
				}
				ev.Payload = map[string]any{"tool_name": toolName, "category": cat, "summary": summary}
				out = append(out, ev)
			}
		}
		if usageMap, ok := msg["usage"].(map[string]any); ok && msgID != "" {
			usgDedup := fmt.Sprintf("claude:%s:usage:msg:%s", m.providerSessionID, msgID)
			ev := base(schema.EventUsageUpdated, usgDedup)
			ev.Usage = &schema.UsagePayload{
				DedupKey:          usgDedup,
				Model:             m.currentModel,
				UsageScope:        schema.UsageScopeMessage,
				AccountingMode:    schema.AccountingPerMessageDeduped,
				ProviderMessageID: msgID,
				StepTokens: &schema.TokenCounts{
					Input:       jsonInt64Ptr(usageMap["input_tokens"]),
					CachedInput: jsonInt64Ptr(usageMap["cache_read_input_tokens"]),
					CacheWrite:  jsonInt64Ptr(usageMap["cache_creation_input_tokens"]),
					Output:      jsonInt64Ptr(usageMap["output_tokens"]),
				},
				CostBasis:     schema.CostBasisUnavailable,
				BillingStatus: schema.BillingUnavailable,
			}
			ev.Payload = map[string]any{"model": m.currentModel, "usage_scope": string(schema.UsageScopeMessage), "provider_message_id": msgID}
			out = append(out, ev)
		}
	case "user":
		msg, _ := raw["message"].(map[string]any)
		if msg == nil {
			return nil
		}
		if content, ok := msg["content"].([]any); ok {
			for _, item := range content {
				blk, _ := item.(map[string]any)
				if blk == nil || blk["type"] != "tool_result" {
					continue
				}
				toolCallID, _ := blk["tool_use_id"].(string)
				if toolCallID == "" {
					continue
				}
				isErr, _ := blk["is_error"].(bool)
				st := schema.ToolStatusSucceeded
				if isErr {
					st = schema.ToolStatusFailed
				}
				ev := base(schema.EventToolCompleted, fmt.Sprintf("claude:%s:stream:tool:%s:completed", m.providerSessionID, toolCallID))
				ev.ProviderToolCallID = toolCallID
				ev.Tool = &schema.ToolPayload{ToolName: "unknown", Category: "other", Status: st}
				ev.Payload = map[string]any{"status": string(st), "is_error": isErr}
				out = append(out, ev)
			}
		}
	case "rate_limit_event":
		info, _ := raw["rate_limit_info"].(map[string]any)
		if info == nil {
			return nil
		}
		var windows []schema.QuotaWindow
		if uw, ok := info["unifiedWindows"].(map[string]any); ok {
			for _, winID := range []string{"five_hour", "seven_day"} {
				wm, ok := uw[winID].(map[string]any)
				if !ok {
					continue
				}
				var dur *int64
				if winID == "five_hour" {
					d := int64(18000)
					dur = &d
				} else if winID == "seven_day" {
					d := int64(604800)
					dur = &d
				}
				var utilPct *float64
				if u, ok := wm["utilization"].(float64); ok {
					v := u * 100.0
					utilPct = &v
				}
				var resetsUTC *string
				if ts, ok := jsonInt64(wm["resetsAt"]); ok {
					s := time.Unix(ts, 0).UTC().Format(time.RFC3339)
					resetsUTC = &s
				}
				var stPtr *string
				if st, ok := wm["status"].(string); ok && st != "" {
					stPtr = &st
				}
				windows = append(windows, schema.QuotaWindow{
					Bucket:          "default",
					WindowID:        winID,
					DurationSeconds: dur,
					UtilizationPct:  utilPct,
					ResetsAtUTC:     resetsUTC,
					Status:          stPtr,
				})
			}
		}
		dedup := fmt.Sprintf("claude:%s:quota:%s", m.providerSessionID, nonEmpty(evUUID, fmt.Sprintf("line_%d%s", m.lineNum, m.rctx.run())))
		ev := base(schema.EventQuotaUpdated, dedup)
		ev.Quota = &schema.QuotaPayload{
			AccountProfileID: m.rctx.AccountProfileID,
			Source:           "claude_rate_limit_event",
			OverageEnabled:   jsonBoolPtr(info["overageEnabled"]),
			IsUsingOverage:   jsonBoolPtr(info["isUsingOverage"]),
			Windows:          windows,
		}
		ev.Payload = map[string]any{"source": "claude_rate_limit_event", "window_count": len(windows)}
		out = append(out, ev)
	case "result":
		isErr, _ := raw["is_error"].(bool)
		if mu, ok := raw["modelUsage"].(map[string]any); ok {
			for modelName, mv := range mu {
				mMap, _ := mv.(map[string]any)
				if mMap == nil {
					continue
				}
				costUSD := jsonFloat64Ptr(mMap["costUSD"])
				costBasis := schema.CostBasisUnavailable
				billing := schema.BillingUnavailable
				if cb, _ := mMap["costBasis"].(string); cb == "list" && costUSD != nil {
					costBasis = schema.CostBasisListEquivalent
					billing = schema.BillingProviderReportedEst
				} else if costUSD != nil {
					// No stated basis: an estimate of unknown kind, never a confirmed charge.
					costBasis = schema.CostBasisEstimatedLocal
					billing = schema.BillingProviderReportedEst
				}
				uDedup := fmt.Sprintf("claude:%s:usage:model:%s:%s", m.providerSessionID, modelName, nonEmpty(evUUID, "result"+m.rctx.run()))
				uev := base(schema.EventUsageUpdated, uDedup)
				uev.Usage = &schema.UsagePayload{
					DedupKey:       uDedup,
					Model:          modelName,
					UsageScope:     schema.UsageScopeModel,
					AccountingMode: schema.AccountingTurnSummary,
					CumulativeTokens: &schema.TokenCounts{
						Input:       jsonInt64Ptr(mMap["inputTokens"]),
						CachedInput: jsonInt64Ptr(mMap["cacheReadInputTokens"]),
						CacheWrite:  jsonInt64Ptr(mMap["cacheCreationInputTokens"]),
						Output:      jsonInt64Ptr(mMap["outputTokens"]),
						Reasoning:   jsonInt64Ptr(mMap["thinkingTokens"]),
					},
					ContextWindowTokens: jsonInt64Ptr(mMap["contextWindow"]),
					CostUSD:             costUSD,
					CostBasis:           costBasis,
					BillingStatus:       billing,
				}
				uev.Payload = map[string]any{"model": modelName, "usage_scope": string(schema.UsageScopeModel), "cost_basis": string(costBasis), "billing_status": string(billing)}
				out = append(out, uev)
			}
		}
		toState := schema.SessionCompleted
		outcome := schema.TaskOutcomeCompleted
		if isErr {
			toState = schema.SessionFailed
			outcome = schema.TaskOutcomeFailed
		}
		endEv := base(schema.EventSessionEnded, fmt.Sprintf("claude:%s:stream:result:%s", m.providerSessionID, nonEmpty(evUUID, "end"+m.rctx.run())))
		endEv.Payload = map[string]any{"to_state": string(toState), "task_outcome": string(outcome), "duration_ms": raw["duration_ms"], "num_turns": raw["num_turns"], "is_error": isErr}
		out = append(out, endEv)
	}
	return out
}

// MapClaudeHookEnvelope maps a live hook payload (including PostToolUseFailure) using strict allowlists.
func MapClaudeHookEnvelope(rctx ReplayContext, hookName string, payload map[string]any, occurred time.Time) []schema.NormalizedEvent {
	if payload == nil {
		return nil
	}
	sid, _ := payload["session_id"].(string)
	toolUseID, _ := payload["tool_use_id"].(string)
	toolName, _ := payload["tool_name"].(string)
	promptID, _ := payload["prompt_id"].(string)

	switch hookName {
	case "SessionStart":
		return []schema.NormalizedEvent{{
			SchemaVersion:       schema.SchemaVersionV1,
			DedupKey:            fmt.Sprintf("claude:%s:hook:SessionStart%s", nonEmpty(sid, rctx.SupervisorSessionID), rctx.run()),
			OccurredAtUTC:       occurred.UTC(),
			SupervisorSessionID: rctx.SupervisorSessionID,
			Provider:            "claude-code",
			AccountProfileID:    rctx.AccountProfileID,
			ProviderSessionID:   sid,
			RepoID:              rctx.RepoID,
			WorktreePath:        rctx.WorktreePath,
			Branch:              rctx.Branch,
			Channel:             schema.ChannelHook,
			Provenance:          schema.ProvenanceObserved,
			EventType:           schema.EventSessionStateChanged,
			Payload:             map[string]any{"to_state": string(schema.SessionStarting), "source": payload["source"]},
			ProviderMeta:        map[string]any{"hook_event_name": "SessionStart"},
		}}
	case "UserPromptSubmit":
		// Strictly allowlist metadata only — never persist raw prompt text!
		return []schema.NormalizedEvent{{
			SchemaVersion:       schema.SchemaVersionV1,
			DedupKey:            fmt.Sprintf("claude:%s:hook:UserPromptSubmit:%s", nonEmpty(sid, rctx.SupervisorSessionID), nonEmpty(promptID, "p1")),
			OccurredAtUTC:       occurred.UTC(),
			SupervisorSessionID: rctx.SupervisorSessionID,
			Provider:            "claude-code",
			AccountProfileID:    rctx.AccountProfileID,
			ProviderSessionID:   sid,
			ProviderTurnID:      promptID,
			RepoID:              rctx.RepoID,
			WorktreePath:        rctx.WorktreePath,
			Branch:              rctx.Branch,
			Channel:             schema.ChannelHook,
			Provenance:          schema.ProvenanceObserved,
			EventType:           schema.EventTurnStarted,
			Payload:             map[string]any{"status": "running", "permission_mode": payload["permission_mode"]},
			ProviderMeta:        map[string]any{"hook_event_name": "UserPromptSubmit"},
		}}
	case "Stop":
		// Strictly allowlist metadata only — never persist raw assistant prose!
		return []schema.NormalizedEvent{{
			SchemaVersion:       schema.SchemaVersionV1,
			DedupKey:            fmt.Sprintf("claude:%s:hook:Stop:%s", nonEmpty(sid, rctx.SupervisorSessionID), nonEmpty(promptID, "p1")),
			OccurredAtUTC:       occurred.UTC(),
			SupervisorSessionID: rctx.SupervisorSessionID,
			Provider:            "claude-code",
			AccountProfileID:    rctx.AccountProfileID,
			ProviderSessionID:   sid,
			ProviderTurnID:      promptID,
			RepoID:              rctx.RepoID,
			WorktreePath:        rctx.WorktreePath,
			Branch:              rctx.Branch,
			Channel:             schema.ChannelHook,
			Provenance:          schema.ProvenanceObserved,
			EventType:           schema.EventTurnCompleted,
			Payload:             map[string]any{"turn_outcome": string(schema.TurnOutcomeCompleted), "stop_hook_active": payload["stop_hook_active"]},
			ProviderMeta:        map[string]any{"hook_event_name": "Stop", "effort": payload["effort"]},
		}}
	case "PreToolUse":
		if toolUseID == "" {
			return nil
		}
		inputMap, _ := payload["tool_input"].(map[string]any)
		summary, cat, fp := summarizeClaudeTool(toolName, inputMap)
		return []schema.NormalizedEvent{{
			SchemaVersion:       schema.SchemaVersionV1,
			DedupKey:            fmt.Sprintf("claude:%s:hook:PreToolUse:%s", sid, toolUseID),
			OccurredAtUTC:       occurred.UTC(),
			SupervisorSessionID: rctx.SupervisorSessionID,
			Provider:            "claude-code",
			AccountProfileID:    rctx.AccountProfileID,
			ProviderSessionID:   sid,
			ProviderTurnID:      promptID,
			ProviderToolCallID:  toolUseID,
			RepoID:              rctx.RepoID,
			WorktreePath:        rctx.WorktreePath,
			Branch:              rctx.Branch,
			Channel:             schema.ChannelHook,
			Provenance:          schema.ProvenanceObserved,
			EventType:           schema.EventToolStarted,
			Tool:                &schema.ToolPayload{ToolName: toolName, Category: cat, Summary: summary, Fingerprint: fp, Status: schema.ToolStatusRunning},
			Payload:             map[string]any{"tool_name": toolName, "category": cat, "summary": summary},
			ProviderMeta:        map[string]any{"hook_event_name": "PreToolUse", "effort": payload["effort"], "permission_mode": payload["permission_mode"]},
		}}
	case "PostToolUse", "PostToolUseFailure":
		if toolUseID == "" {
			return nil
		}
		inputMap, _ := payload["tool_input"].(map[string]any)
		summary, cat, fp := summarizeClaudeTool(toolName, inputMap)
		st := schema.ToolStatusSucceeded
		if hookName == "PostToolUseFailure" {
			st = schema.ToolStatusFailed
		}
		errSummary := ""
		if eStr, ok := payload["error"].(string); ok && eStr != "" {
			errSummary = redact.TruncateSummary(eStr, 200)
		}
		p := map[string]any{"tool_name": toolName, "status": string(st), "duration_ms": runTime(toolName, payload)}
		if errSummary != "" {
			p["error_summary"] = errSummary
		}
		if isInt, ok := payload["is_interrupt"].(bool); ok {
			p["is_interrupt"] = isInt
		}
		return []schema.NormalizedEvent{{
			SchemaVersion:       schema.SchemaVersionV1,
			DedupKey:            fmt.Sprintf("claude:%s:hook:%s:%s", sid, hookName, toolUseID),
			OccurredAtUTC:       occurred.UTC(),
			SupervisorSessionID: rctx.SupervisorSessionID,
			Provider:            "claude-code",
			AccountProfileID:    rctx.AccountProfileID,
			ProviderSessionID:   sid,
			ProviderTurnID:      promptID,
			ProviderToolCallID:  toolUseID,
			RepoID:              rctx.RepoID,
			WorktreePath:        rctx.WorktreePath,
			Branch:              rctx.Branch,
			Channel:             schema.ChannelHook,
			Provenance:          schema.ProvenanceObserved,
			EventType:           schema.EventToolCompleted,
			Tool:                &schema.ToolPayload{ToolName: toolName, Category: cat, Summary: summary, Fingerprint: fp, Status: st, DurationMS: jsonInt64Ptr(runTime(toolName, payload))},
			Payload:             p,
			ProviderMeta:        map[string]any{"hook_event_name": hookName, "effort": payload["effort"]},
		}}
	}
	return nil
}

// CodexToolStatus maps the item status enum of Codex 0.177.3 (completed | failed | declined).
// Anything else on item/completed is unknown, never assumed to have succeeded.
func CodexToolStatus(raw string) schema.ToolStatus {
	switch raw {
	case "completed":
		return schema.ToolStatusSucceeded
	case "failed":
		return schema.ToolStatusFailed
	case "declined":
		return schema.ToolStatusDenied
	default:
		return schema.ToolStatusUnknown
	}
}

// CodexRPCMapper maintains minimal per-session state while mapping live codex app-server JSON-RPC messages.
type CodexRPCMapper struct {
	rctx            ReplayContext
	providerVersion string
	currentModel    string
	threadID        string
	currentTurnID   string
	profileID       string
	rateLimitSeq    int
	lineNum         int
}

func NewCodexRPCMapper(rctx ReplayContext) *CodexRPCMapper {
	return &CodexRPCMapper{rctx: rctx, profileID: rctx.AccountProfileID}
}

func (m *CodexRPCMapper) ThreadID() string { return m.threadID }

func (m *CodexRPCMapper) MapServerMessage(msg map[string]any, occurred time.Time) []schema.NormalizedEvent {
	m.lineNum++
	if msg == nil {
		return nil
	}
	method, _ := msg["method"].(string)
	var out []schema.NormalizedEvent

	if method == "" {
		res, _ := msg["result"].(map[string]any)
		if res == nil {
			return nil
		}
		if wr, ok := res["workspaceRouting"].(map[string]any); ok {
			if acctID, ok := wr["chatgptAccountId"].(string); ok && acctID != "" {
				m.profileID = redact.OpaqueProfileID("codex", acctID)
			}
		}
		if acctID, ok := res["accountId"].(string); ok && acctID != "" {
			m.profileID = redact.OpaqueProfileID("codex", acctID)
		}
		if th, ok := res["thread"].(map[string]any); ok {
			if id, ok := th["id"].(string); ok && id != "" {
				m.threadID = id
			}
			if mdl, ok := res["model"].(string); ok && mdl != "" {
				m.currentModel = mdl
			}
			if v, ok := th["cliVersion"].(string); ok && v != "" {
				m.providerVersion = v
			}
			out = append(out, schema.NormalizedEvent{
				SchemaVersion:       schema.SchemaVersionV1,
				DedupKey:            fmt.Sprintf("codex:%s:rpc:thread_start_res%s", m.threadID, m.rctx.run()),
				OccurredAtUTC:       occurred.UTC(),
				SupervisorSessionID: m.rctx.SupervisorSessionID,
				Provider:            "codex",
				ProviderVersion:     m.providerVersion,
				AccountProfileID:    m.profileID,
				ProviderSessionID:   m.threadID,
				RepoID:              m.rctx.RepoID,
				WorktreePath:        m.rctx.WorktreePath,
				Branch:              m.rctx.Branch,
				Channel:             schema.ChannelJSONRPC,
				Provenance:          schema.ProvenanceObserved,
				EventType:           schema.EventSessionStateChanged,
				Payload:             map[string]any{"to_state": string(schema.SessionRunning), "model": m.currentModel, "reported_sandbox": res["sandbox"]},
				ProviderMeta:        map[string]any{"approval_policy": res["approvalPolicy"], "reasoning_effort": res["reasoningEffort"]},
			})
		}
		if _, ok := res["rateLimits"].(map[string]any); ok {
			m.rateLimitSeq++
			if qev := mapCodexQuota(res, "codex_rpc_read", m.rateLimitSeq, m.threadID, m.profileID, m.providerVersion, occurred.UTC(), m.rctx); qev != nil {
				out = append(out, *qev)
			}
		}
		return out
	}

	params, _ := msg["params"].(map[string]any)
	if params == nil {
		return nil
	}
	if tid, ok := params["threadId"].(string); ok && tid != "" {
		m.threadID = tid
	}
	// Attribute by the message's own turnId. Only turn/started advances currentTurnID, so a late
	// event from an earlier turn cannot redirect later events.
	turnID, _ := params["turnId"].(string)
	if turnID == "" {
		turnID = m.currentTurnID
	} else if m.currentTurnID == "" {
		m.currentTurnID = turnID
	}

	base := func(nt schema.EventType, dedup string) schema.NormalizedEvent {
		return schema.NormalizedEvent{
			SchemaVersion:       schema.SchemaVersionV1,
			DedupKey:            dedup,
			OccurredAtUTC:       occurred.UTC(),
			SupervisorSessionID: m.rctx.SupervisorSessionID,
			Provider:            "codex",
			ProviderVersion:     m.providerVersion,
			AccountProfileID:    m.profileID,
			ProviderSessionID:   m.threadID,
			ProviderTurnID:      turnID,
			RepoID:              m.rctx.RepoID,
			WorktreePath:        m.rctx.WorktreePath,
			Branch:              m.rctx.Branch,
			Channel:             schema.ChannelJSONRPC,
			Provenance:          schema.ProvenanceObserved,
			EventType:           nt,
		}
	}

	switch method {
	case "configWarning":
		summary, _ := params["summary"].(string)
		ev := base(schema.EventWarningRaised, fmt.Sprintf("codex:%s:rpc:configWarning:%s:%d%s", nonEmpty(m.threadID, "init"), m.rctx.SupervisorSessionID, m.lineNum, m.rctx.run()))
		ev.Payload = map[string]any{"severity": "warning", "message": redact.TruncateSummary(summary, 240)}
		out = append(out, ev)
	case "turn/started":
		turnMap, _ := params["turn"].(map[string]any)
		tid := m.currentTurnID
		if turnMap != nil {
			if id, ok := turnMap["id"].(string); ok && id != "" {
				tid = id
				m.currentTurnID = id
			}
		}
		ev := base(schema.EventTurnStarted, fmt.Sprintf("codex:%s:rpc:turn:%s:started", m.threadID, tid))
		ev.ProviderTurnID = tid
		ev.Payload = map[string]any{"status": "running"}
		out = append(out, ev)
	case "item/started", "item/completed":
		item, _ := params["item"].(map[string]any)
		if item == nil {
			return nil
		}
		itemType, _ := item["type"].(string)
		if itemType != "commandExecution" && itemType != "fileChange" && itemType != "mcpToolCall" {
			return nil
		}
		itemID, _ := item["id"].(string)
		cmdStr, _ := item["command"].(string)
		cat := "shell"
		if itemType == "fileChange" {
			cat = "file_write"
		} else if itemType == "mcpToolCall" {
			cat = "mcp"
		}
		summary := redact.TruncateSummary(cmdStr, 200)
		if changes, _ := item["changes"].([]any); summary == "" && len(changes) > 0 {
			var names []string
			for _, c := range changes {
				m, _ := c.(map[string]any)
				p, _ := m["path"].(string)
				names = append(names, filepath.Base(p))
			}
			summary = redact.TruncateSummary(strings.Join(names, ", "), 200)
		}
		if summary == "" {
			summary = itemType
		}
		fp := fingerprintCmd(cmdStr)
		if method == "item/started" {
			ev := base(schema.EventToolStarted, fmt.Sprintf("codex:%s:rpc:item:%s:started", m.threadID, itemID))
			ev.ProviderToolCallID = itemID
			ev.Tool = &schema.ToolPayload{ToolName: itemType, Category: cat, Summary: summary, Fingerprint: fp, Status: schema.ToolStatusRunning}
			ev.Payload = map[string]any{"tool_name": itemType, "category": cat, "summary": summary}
			out = append(out, ev)
		} else {
			rawStatus, _ := item["status"].(string)
			st := CodexToolStatus(rawStatus)
			var exitCode *int
			if ec, ok := jsonInt64(item["exitCode"]); ok {
				v := int(ec)
				exitCode = &v
			}
			ev := base(schema.EventToolCompleted, fmt.Sprintf("codex:%s:rpc:item:%s:completed", m.threadID, itemID))
			ev.ProviderToolCallID = itemID
			ev.Tool = &schema.ToolPayload{ToolName: itemType, Category: cat, Summary: summary, Fingerprint: fp, Status: st, ExitCode: exitCode, DurationMS: jsonInt64Ptr(item["durationMs"])}
			ev.Payload = map[string]any{"tool_name": itemType, "status": string(st), "exit_code": exitCode, "duration_ms": item["durationMs"]}
			ev.ProviderMeta = map[string]any{"raw_status": rawStatus}
			out = append(out, ev)
		}
	case "thread/tokenUsage/updated":
		tu, _ := params["tokenUsage"].(map[string]any)
		if tu == nil {
			return nil
		}
		tot, _ := tu["total"].(map[string]any)
		last, _ := tu["last"].(map[string]any)
		cumTotal, _ := jsonInt64(tot["totalTokens"])
		dedup := fmt.Sprintf("codex:%s:usage:%s:cum:%d", m.threadID, turnID, cumTotal)
		ev := base(schema.EventUsageUpdated, dedup)
		ev.Usage = &schema.UsagePayload{
			DedupKey:       dedup,
			Model:          m.currentModel,
			UsageScope:     schema.UsageScopeSession,
			AccountingMode: schema.AccountingCumulativeAndDelta,
			StepTokens: &schema.TokenCounts{
				Total:       jsonInt64Ptr(last["totalTokens"]),
				Input:       jsonInt64Ptr(last["inputTokens"]),
				CachedInput: jsonInt64Ptr(last["cachedInputTokens"]),
				CacheWrite:  jsonInt64Ptr(last["cacheWriteInputTokens"]),
				Output:      jsonInt64Ptr(last["outputTokens"]),
				Reasoning:   jsonInt64Ptr(last["reasoningOutputTokens"]),
			},
			CumulativeTokens: &schema.TokenCounts{
				Total:       jsonInt64Ptr(tot["totalTokens"]),
				Input:       jsonInt64Ptr(tot["inputTokens"]),
				CachedInput: jsonInt64Ptr(tot["cachedInputTokens"]),
				CacheWrite:  jsonInt64Ptr(tot["cacheWriteInputTokens"]),
				Output:      jsonInt64Ptr(tot["outputTokens"]),
				Reasoning:   jsonInt64Ptr(tot["reasoningOutputTokens"]),
			},
			ContextWindowTokens: jsonInt64Ptr(tu["modelContextWindow"]),
			CostUSD:             nil,
			CostBasis:           schema.CostBasisUnavailable,
			BillingStatus:       schema.BillingUnavailable,
		}
		ev.Payload = map[string]any{"model": m.currentModel, "usage_scope": string(schema.UsageScopeSession), "cost_basis": string(schema.CostBasisUnavailable), "billing_status": string(schema.BillingUnavailable)}
		out = append(out, ev)
	case "account/rateLimits/updated":
		m.rateLimitSeq++
		if qev := mapCodexQuota(params, "codex_rpc_push", m.rateLimitSeq, m.threadID, m.profileID, m.providerVersion, occurred.UTC(), m.rctx); qev != nil {
			out = append(out, *qev)
		}
	case "turn/completed":
		turnMap, _ := params["turn"].(map[string]any)
		tid := m.currentTurnID
		rawStatus := "completed"
		var durMS any
		if turnMap != nil {
			if id, ok := turnMap["id"].(string); ok && id != "" {
				tid = id
			}
			if s, ok := turnMap["status"].(string); ok && s != "" {
				rawStatus = s
			}
			durMS = turnMap["durationMs"]
		}
		evType := schema.EventTurnCompleted
		outcome := schema.TurnOutcomeCompleted
		sessState := schema.SessionAwaitingInput
		taskOut := schema.TaskOutcomeCompleted
		if rawStatus == "failed" {
			evType = schema.EventTurnFailed
			outcome = schema.TurnOutcomeFailed
			taskOut = schema.TaskOutcomeFailed // the thread itself stays usable
		} else if rawStatus == "interrupted" {
			evType = schema.EventTurnInterrupted
			outcome = schema.TurnOutcomeInterrupted
			sessState = schema.SessionInterrupted
			taskOut = schema.TaskOutcomeUncertain
		}
		tev := base(evType, fmt.Sprintf("codex:%s:rpc:turn:%s:completed", m.threadID, tid))
		tev.ProviderTurnID = tid
		tev.Payload = map[string]any{"turn_outcome": string(outcome), "duration_ms": durMS, "raw_status": rawStatus}
		out = append(out, tev)

		sev := base(schema.EventSessionStateChanged, fmt.Sprintf("codex:%s:rpc:session_after_turn:%s", m.threadID, tid))
		sev.ProviderTurnID = tid
		sev.Payload = map[string]any{"to_state": string(sessState), "task_outcome": string(taskOut)}
		out = append(out, sev)
	}
	return out
}
