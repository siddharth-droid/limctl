package replay

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestProjectedHookPayloadMapsIdentically(t *testing.T) {
	big := strings.Repeat("file content ", 100_000)
	for _, tc := range []struct {
		hook string
		p    map[string]any
	}{
		{"PreToolUse", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "pytest -x", "description": big}}},
		{"PreToolUse", map[string]any{"tool_name": "Write", "tool_input": map[string]any{"file_path": "/a/b.go", "content": big}}},
		{"PostToolUse", map[string]any{"tool_name": "Read", "duration_ms": 5.0, "tool_input": map[string]any{"file_path": "/a/b.go"}, "tool_response": map[string]any{"content": big}}},
		{"PostToolUseFailure", map[string]any{"tool_name": "Bash", "error": "Exit code 1", "is_interrupt": false, "tool_input": map[string]any{"command": "false"}}},
		{"SessionStart", map[string]any{"source": "startup", "transcript_path": big}},
		{"UserPromptSubmit", map[string]any{"prompt": big, "permission_mode": "default"}},
		{"Stop", map[string]any{"stop_hook_active": false, "effort": "high", "last_assistant_message": big}},
	} {
		tc.p["session_id"], tc.p["tool_use_id"], tc.p["prompt_id"] = "s", "toolu_1", "p1"
		now := time.Unix(1, 0)
		slim := ProjectHookPayload(tc.p)
		full := MapClaudeHookEnvelope(ReplayContext{SupervisorSessionID: "x"}, tc.hook, tc.p, now)
		got := MapClaudeHookEnvelope(ReplayContext{SupervisorSessionID: "x"}, tc.hook, slim, now)
		if len(full) == 0 || !reflect.DeepEqual(full, got) {
			t.Errorf("%s: projection changed the mapped event\nfull %+v\nslim %+v", tc.hook, full, got)
		}
		if b, _ := json.Marshal(slim); len(b) > 1024 {
			t.Errorf("%s: projected payload still %d bytes", tc.hook, len(b))
		}
	}
}
