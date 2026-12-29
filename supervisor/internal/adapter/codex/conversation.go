package codex

import (
	"encoding/json"
	"strings"

	"agent-supervisor/internal/conversation"
	"agent-supervisor/internal/replay"
)

// record maps Codex notifications to conversation items. Reasoning items are ignored on purpose.
func (s *Session) record(method string, params map[string]any) {
	rec := s.cfg.Conversation
	if rec == nil {
		return
	}
	str := func(m map[string]any, k string) string { v, _ := m[k].(string); return v }
	turn := str(params, "turnId")
	key := func(item string) string { return "codex:" + turn + ":" + item }

	switch method {
	case "item/agentMessage/delta":
		rec.Update(key(str(params, "itemId")), conversation.Assistant, func(i *conversation.Item) { i.Text += str(params, "delta") })
	case "item/commandExecution/outputDelta":
		rec.Update(key(str(params, "itemId")), conversation.ToolCall, func(i *conversation.Item) { i.Tool.Output += str(params, "delta") })
	case "item/fileChange/patchUpdated":
		rec.Update(key(str(params, "itemId")), conversation.ToolCall, func(i *conversation.Item) {
			i.Tool.Files = changedFiles(params["changes"], conversation.Proposed)
		})
	case "error":
		if e, _ := params["error"].(map[string]any); e != nil && params["willRetry"] != true {
			b, _ := json.Marshal(params["error"])
			rec.Say(key("error:"+string(b)), conversation.Notice, str(e, "message"))
		}
	case "turn/completed":
		t, _ := params["turn"].(map[string]any)
		if e, _ := t["error"].(map[string]any); e != nil {
			rec.Say("codex:"+str(t, "id")+":error", conversation.Notice, str(e, "message"))
		}
		rec.Settle(str(t, "status") != "completed")
	case "item/started", "item/completed":
		item, _ := params["item"].(map[string]any)
		id, done := key(str(item, "id")), method == "item/completed"
		finish := func(i *conversation.Item) {
			if done {
				i.Status = conversation.Complete
			}
		}
		switch typ := str(item, "type"); typ {
		case "agentMessage":
			rec.Update(id, conversation.Assistant, func(i *conversation.Item) {
				if t := str(item, "text"); t != "" {
					i.Text = t
				}
				finish(i)
			})
		case "commandExecution", "mcpToolCall", "webSearch":
			rec.Update(id, conversation.ToolCall, func(i *conversation.Item) {
				t := i.Tool
				t.Name, t.Input = map[string]string{"commandExecution": "Command", "mcpToolCall": "MCP tool", "webSearch": "Web search"}[typ], str(item, "command")
				if typ == "mcpToolCall" {
					t.Input = str(item, "server") + " " + str(item, "tool")
				} else if typ == "webSearch" {
					t.Input = str(item, "query")
				}
				if !done {
					return
				}
				if out := str(item, "aggregatedOutput"); out != "" {
					t.Output, t.Clipped = out, false
				}
				if c, ok := item["exitCode"].(float64); ok {
					n := int(c)
					t.ExitCode = &n
				}
				t.Status = string(replay.CodexToolStatus(str(item, "status")))
				actions, _ := item["commandActions"].([]any)
				t.Files = nil
				for _, a := range actions {
					if m, _ := a.(map[string]any); str(m, "type") == "read" && str(m, "path") != "" && t.Status == "succeeded" {
						t.Files = append(t.Files, conversation.File{Path: str(m, "path"), Action: "read", State: conversation.Applied})
					}
				}
				finish(i)
			})
		case "fileChange":
			rec.Update(id, conversation.ToolCall, func(i *conversation.Item) {
				state := conversation.Proposed
				if done {
					i.Tool.Status = string(replay.CodexToolStatus(str(item, "status")))
					state = map[string]conversation.FileState{"succeeded": conversation.Applied, "denied": conversation.Declined, "failed": conversation.Failed}[i.Tool.Status]
					if state == "" {
						state = conversation.Unknown
					}
				}
				i.Tool.Name, i.Tool.Files = "Edit files", changedFiles(item["changes"], state)
				if later := s.runLater(item); done && len(later) > 0 {
					i.Tool.Notes = []conversation.Note{{Kind: "runs_later", Paths: later}}
				}
				finish(i)
			})
		}
	}
}

// changedFiles converts Codex changes. Updates arrive as unified diffs; additions and deletions as the
// file's plain content.
func changedFiles(changes any, state conversation.FileState) []conversation.File {
	list, _ := changes.([]any)
	var out []conversation.File
	for _, c := range list {
		m, _ := c.(map[string]any)
		kind, _ := m["kind"].(map[string]any)
		f := conversation.File{State: state}
		f.Path, _ = m["path"].(string)
		f.Diff, _ = m["diff"].(string)
		switch kind["type"] {
		case "add":
			f.Action, f.Diff = "create", conversation.WholeFile(f.Diff, true)
		case "delete":
			f.Action, f.Diff = "delete", conversation.WholeFile(f.Diff, false)
		default:
			f.Action = "modify"
			f.MovePath, _ = kind["move_path"].(string)
			if f.MovePath != "" {
				f.Diff, _, _ = strings.Cut(f.Diff, "\n\n\nMoved to: ")
			}
		}
		out = append(out, f)
	}
	return out
}
