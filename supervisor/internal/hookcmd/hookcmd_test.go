package hookcmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-supervisor/internal/adapter/claude"
)

func TestToolsAreBlockedWhenNobodyCanDecide(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "hook.json")
	b, _ := json.Marshal(claude.HookConfig{Socket: "/nonexistent.sock", Token: "t", Session: "s"})
	_ = os.WriteFile(cfg, b, 0o600)
	call := func(tool string) string {
		return `{"tool_name":"` + tool + `","tool_use_id":"u","tool_input":{"command":"ls"}}`
	}
	for name, tc := range map[string]struct {
		args []string
		in   string
		want int
	}{
		"command, no supervisor":      {[]string{"--config", cfg, "--event", "PreToolUse"}, call("Bash"), 2},
		"writing, no supervisor":      {[]string{"--config", cfg, "--event", "PreToolUse"}, call("Write"), 2},
		"command tool, no supervisor": {[]string{"--config", cfg, "--event", "PreToolUse"}, call("mcp__limctl__run"), 2},
		"unknown tool, no supervisor": {[]string{"--config", cfg, "--event", "PreToolUse"}, call("SomethingNew"), 2},
		"unreadable input":            {[]string{"--config", cfg, "--event", "PreToolUse"}, "{", 2},
		"no tool name":                {[]string{"--config", cfg, "--event", "PreToolUse"}, "{}", 2},
		"missing configuration":       {[]string{"--config", cfg + "x", "--event", "PreToolUse"}, call("Bash"), 2},
		"bad flag":                    {[]string{"--nope"}, call("Bash"), 2},
		"confined file tool":          {[]string{"--config", cfg, "--event", "PreToolUse"}, call("Read"), 0},
		"report only":                 {[]string{"--config", cfg, "--event", "PostToolUse"}, call("Bash"), 0},
	} {
		var out, errs bytes.Buffer
		if got := Run(tc.args, strings.NewReader(tc.in), &out, &errs); got != tc.want {
			t.Errorf("%s: exit %d, want %d", name, got, tc.want)
		}
		if strings.Contains(out.String(), "allow") {
			t.Errorf("%s: allowed: %s", name, out.String())
		}
	}
}
