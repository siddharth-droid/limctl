package replay

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/schema"
)

// ReplayContext carries local attribution metadata supplied by the supervisor or replay harness.
type ReplayContext struct {
	SupervisorSessionID string
	AccountProfileID    string
	RepoID              string
	WorktreePath        string
	Branch              string
	// RunKey distinguishes processes of a resumed session, whose provider IDs repeat. Empty for the
	// first or only run.
	RunKey string
}

func (c ReplayContext) run() string {
	if c.RunKey == "" {
		return ""
	}
	return ":" + c.RunKey
}

// MapClaudeStreamFile replays a Claude Code stream-json capture through ClaudeStreamMapper, the same
// code that maps live output.
func MapClaudeStreamFile(path string, rctx ReplayContext) ([]schema.NormalizedEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var events []schema.NormalizedEvent
	mapper := NewClaudeStreamMapper(rctx)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for lineNum := 1; scanner.Scan(); lineNum++ {
		events = append(events, mapper.MapLine(scanner.Text(), time.Unix(1797926400+int64(lineNum), 0).UTC())...)
	}
	return events, scanner.Err()
}

// MapClaudeHooksFile parses a Claude Code project-local hooks capture into normalized events
// correlated on provider_tool_call_id (tool_use_id) without storing raw prompts or file contents.
func MapClaudeHooksFile(path string, rctx ReplayContext) ([]schema.NormalizedEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var events []schema.NormalizedEvent
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		hookName, _ := rec["event_name"].(string)
		payload, _ := rec["payload"].(map[string]any)
		if payload == nil {
			continue
		}
		sid, _ := payload["session_id"].(string)
		toolUseID, _ := payload["tool_use_id"].(string)
		toolName, _ := payload["tool_name"].(string)
		promptID, _ := payload["prompt_id"].(string)
		occurred := parseTimestampOr(rec["ts"], time.Unix(1797926400+int64(lineNum), 0).UTC())

		switch hookName {
		case "PreToolUse":
			if toolUseID == "" {
				continue
			}
			inputMap, _ := payload["tool_input"].(map[string]any)
			summary, cat, fp := summarizeClaudeTool(toolName, inputMap)
			events = append(events, schema.NormalizedEvent{
				SchemaVersion:       schema.SchemaVersionV1,
				DedupKey:            fmt.Sprintf("claude:%s:hook:PreToolUse:%s", sid, toolUseID),
				OccurredAtUTC:       occurred,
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
				Tool: &schema.ToolPayload{
					ToolName:    toolName,
					Category:    cat,
					Summary:     summary,
					Fingerprint: fp,
					Status:      schema.ToolStatusRunning,
				},
				Payload: map[string]any{
					"tool_name": toolName,
					"category":  cat,
					"summary":   summary,
				},
				ProviderMeta: map[string]any{
					"hook_event_name": "PreToolUse",
					"effort":          payload["effort"],
					"permission_mode": payload["permission_mode"],
				},
			})

		case "PostToolUse", "PostToolUseFailure":
			if toolUseID == "" {
				continue
			}
			inputMap, _ := payload["tool_input"].(map[string]any)
			summary, cat, fp := summarizeClaudeTool(toolName, inputMap)
			st := schema.ToolStatusSucceeded
			if hookName == "PostToolUseFailure" {
				st = schema.ToolStatusFailed
			}
			events = append(events, schema.NormalizedEvent{
				SchemaVersion:       schema.SchemaVersionV1,
				DedupKey:            fmt.Sprintf("claude:%s:hook:%s:%s", sid, hookName, toolUseID),
				OccurredAtUTC:       occurred,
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
				Tool: &schema.ToolPayload{
					ToolName:    toolName,
					Category:    cat,
					Summary:     summary,
					Fingerprint: fp,
					Status:      st,
					DurationMS:  jsonInt64Ptr(runTime(toolName, payload)),
				},
				Payload: map[string]any{
					"tool_name":   toolName,
					"status":      string(st),
					"duration_ms": runTime(toolName, payload),
				},
				ProviderMeta: map[string]any{
					"hook_event_name": hookName,
					"effort":          payload["effort"],
				},
			})
		}
	}
	return events, scanner.Err()
}

// RunTool is the name Claude Code gives to the supervisor's own tool for running a command (`limctl mcp`).
const RunTool = "mcp__limctl__run"

// runTime returns how long Claude Code says a tool ran. For the supervisor's own tool that includes the wait
// for an approval, so it is left out: the supervisor measures those commands itself.
func runTime(tool string, payload map[string]any) any {
	if tool == RunTool {
		return nil
	}
	return payload["duration_ms"]
}

func summarizeClaudeTool(toolName string, input map[string]any) (summary, category, fingerprint string) {
	switch toolName {
	case "Bash", RunTool:
		cmd, _ := input["command"].(string)
		clean := redact.TruncateSummary(cmd, 200)
		return clean, "shell", fingerprintCmd(clean)
	case "Read":
		p, _ := input["file_path"].(string)
		return redact.TruncateSummary(filepath.Base(p), 120), "file_read", ""
	case "Write", "Edit":
		p, _ := input["file_path"].(string)
		return redact.TruncateSummary(filepath.Base(p), 120), "file_write", ""
	default:
		if strings.HasPrefix(toolName, "mcp__") {
			return redact.TruncateSummary(toolName, 120), "mcp", ""
		}
		return redact.TruncateSummary(toolName, 120), "other", ""
	}
}

func fingerprintCmd(cmd string) string {
	norm := strings.Join(strings.Fields(strings.TrimSpace(cmd)), " ")
	if norm == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:8])
}

func parseTimestampOr(v any, fallback time.Time) time.Time {
	if s, ok := v.(string); ok && s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC()
		}
	}
	return fallback
}

func jsonInt64(v any) (int64, bool) {
	switch t := v.(type) {
	case float64:
		return int64(t), true
	case int64:
		return t, true
	case int:
		return int64(t), true
	default:
		return 0, false
	}
}

func jsonInt64Ptr(v any) *int64 {
	n, ok := jsonInt64(v)
	if !ok {
		return nil
	}
	return &n
}

func jsonFloat64Ptr(v any) *float64 {
	if f, ok := v.(float64); ok {
		return &f
	}
	return nil
}

func jsonBoolPtr(v any) *bool {
	if b, ok := v.(bool); ok {
		return &b
	}
	return nil
}

func nonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
