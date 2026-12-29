package claude

import (
	"encoding/json"
	"fmt"
	"strings"

	"agent-supervisor/internal/conversation"
	"agent-supervisor/internal/replay"
)

// recorder maps Claude Code stream frames to conversation items. Thinking blocks are ignored on purpose.
type recorder struct {
	rec      *conversation.Recorder
	message  string          // message being streamed
	streamed map[string]bool // messages whose text arrived as deltas
}

func str(m map[string]any, k string) string { v, _ := m[k].(string); return v }

func (r *recorder) line(line string) {
	if r.rec == nil {
		return
	}
	var f map[string]any
	if json.Unmarshal([]byte(line), &f) != nil || f["parent_tool_use_id"] != nil {
		return
	}
	switch str(f, "type") {
	case "stream_event":
		ev, _ := f["event"].(map[string]any)
		id := fmt.Sprintf("claude:%s:%v", r.message, ev["index"])
		switch str(ev, "type") {
		case "message_start":
			m, _ := ev["message"].(map[string]any)
			r.message = str(m, "id")
		case "content_block_delta":
			d, _ := ev["delta"].(map[string]any)
			if str(d, "type") == "text_delta" {
				r.streamed[r.message] = true
				r.rec.Update(id, conversation.Assistant, func(i *conversation.Item) { i.Text += str(d, "text") })
			}
		case "content_block_stop":
			if r.streamed[r.message] {
				r.rec.Finish(id)
			}
		}
	case "assistant":
		m, _ := f["message"].(map[string]any)
		content, _ := m["content"].([]any)
		for n, c := range content {
			b, _ := c.(map[string]any)
			switch str(b, "type") {
			case "text":
				if !r.streamed[str(m, "id")] {
					r.rec.Say(fmt.Sprintf("claude:%s:%s:%d", str(m, "id"), str(f, "uuid"), n), conversation.Assistant, str(b, "text"))
				}
			case "tool_use":
				in, _ := b["input"].(map[string]any)
				r.rec.Update("claude:"+str(b, "id"), conversation.ToolCall, func(i *conversation.Item) { describe(i.Tool, str(b, "name"), in) })
			}
		}
	case "user":
		m, _ := f["message"].(map[string]any)
		content, _ := m["content"].([]any)
		for _, c := range content {
			if b, _ := c.(map[string]any); str(b, "type") == "tool_result" {
				r.result(b, f["tool_use_result"])
			}
		}
	case "result":
		if f["is_error"] == true {
			text := str(f, "result")
			if text == "" {
				text = strings.ReplaceAll(str(f, "subtype"), "_", " ")
			}
			r.rec.Say("claude:result:"+str(f, "uuid"), conversation.Notice, text)
		}
		r.rec.Settle(f["is_error"] == true)
	}
}

// describe fills in what the agent asked for. Nothing has happened yet.
func describe(t *conversation.Tool, name string, in map[string]any) {
	t.Name = name
	path := str(in, "file_path")
	switch name {
	case "Bash", replay.RunTool:
		t.Name, t.Input = "Command", str(in, "command")
	case "Read":
		t.Input, t.Files = path, []conversation.File{{Path: path, Action: "read", State: conversation.Proposed}}
	case "Edit":
		t.Input = path
		t.Files = []conversation.File{{Path: path, Action: "modify", State: conversation.Proposed, Diff: conversation.Replacement(str(in, "old_string"), str(in, "new_string"))}}
	case "Write":
		// Whether this creates or replaces the file is only known from the result.
		t.Input = path
		t.Files = []conversation.File{{Path: path, Action: "modify", State: conversation.Proposed, Diff: conversation.WholeFile(str(in, "content"), true)}}
	case "Grep", "Glob":
		t.Input = str(in, "pattern")
	}
}

func (r *recorder) result(b map[string]any, detail any) {
	failed := b["is_error"] == true
	r.rec.Update("claude:"+str(b, "tool_use_id"), conversation.ToolCall, func(i *conversation.Item) {
		t := i.Tool
		i.Status = conversation.Complete
		switch {
		case t.Status == "denied": // our gate refused it; Claude reports that as an error
		case failed:
			t.Status = "failed"
		default:
			t.Status = "succeeded"
		}
		if t.Name != "Edit" && t.Name != "Write" || failed {
			t.Output, t.Clipped = resultText(b["content"]), false
		}
		state := map[string]conversation.FileState{"succeeded": conversation.Applied, "failed": conversation.Failed, "denied": conversation.Declined}[t.Status]
		d, _ := detail.(map[string]any)
		for k := range t.Files {
			t.Files[k].State = state
			if state != conversation.Applied || t.Files[k].Action == "read" {
				continue
			}
			if str(d, "type") == "create" {
				t.Files[k].Action = "create"
				if c, ok := d["content"].(string); ok {
					t.Files[k].Diff = conversation.WholeFile(c, true)
				}
			} else if diff := patchText(d["structuredPatch"]); diff != "" {
				t.Files[k].Diff = diff
			}
		}
	})
}

func resultText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var out []string
	list, _ := v.([]any)
	for _, c := range list {
		if b, _ := c.(map[string]any); str(b, "type") == "text" {
			out = append(out, str(b, "text"))
		}
	}
	return strings.Join(out, "\n")
}

func patchText(v any) string {
	hunks, _ := v.([]any)
	var b strings.Builder
	for _, h := range hunks {
		m, _ := h.(map[string]any)
		fmt.Fprintf(&b, "@@ -%v,%v +%v,%v @@\n", m["oldStart"], m["oldLines"], m["newStart"], m["newLines"])
		lines, _ := m["lines"].([]any)
		for _, l := range lines {
			fmt.Fprintf(&b, "%v\n", l)
		}
	}
	return b.String()
}
