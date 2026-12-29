package replay

import "fmt"

// maxHookString bounds each forwarded string. Longer values are replaced, not cut, because cutting
// could split a secret so that redaction no longer recognises it.
const maxHookString = 32 << 10

// hookKeys are the only top-level hook fields MapClaudeHookEnvelope reads.
var hookKeys = []string{
	"session_id", "tool_use_id", "tool_name", "prompt_id", "source", "permission_mode",
	"stop_hook_active", "effort", "duration_ms", "error", "is_interrupt", "raw_parse_error",
}

// ProjectHookPayload keeps only the hook fields the mapper uses. Claude includes whole file contents
// and command output (tool_response, tool_input.content), which are never stored but would otherwise
// be redacted and sent while Claude waits for the hook.
func ProjectHookPayload(in map[string]any) map[string]any {
	out := pick(in, hookKeys)
	if ti, ok := in["tool_input"].(map[string]any); ok {
		out["tool_input"] = pick(ti, []string{"command", "file_path"})
	}
	return out
}

func pick(in map[string]any, keys []string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		v, ok := in[k]
		if !ok {
			continue
		}
		if s, isStr := v.(string); isStr && len(s) > maxHookString {
			v = fmt.Sprintf("[omitted: %d bytes]", len(s))
		}
		out[k] = v
	}
	return out
}
