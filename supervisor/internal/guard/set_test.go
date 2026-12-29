package guard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSet(t *testing.T) {
	base, _ := filepath.EvalSymlinks(t.TempDir())
	root := base + "/repo"
	for _, d := range []string{"repo/src", "repo/.claude", "repo/real", "repo/bare/objects", "repo/bare/refs", "outside", "repo/half/refs"} {
		_ = os.MkdirAll(base+"/"+d, 0o755)
	}
	for _, f := range []string{"repo/a.txt", "repo/bare/HEAD", "repo/bare/config", "outside/f", "repo/linked", "repo/.mcp.json"} {
		_ = os.WriteFile(base+"/"+f, nil, 0o644)
	}
	for link, to := range map[string]string{"out": "../outside", "alias": ".claude", ".codex": "real", "nowhere": "missing", "loop": "loop", "flink": "a.txt"} {
		_ = os.Symlink(to, root+"/"+link)
	}
	_ = os.Link(root+"/linked", root+"/other-name")
	_ = os.Link(root+"/.mcp.json", root+"/plain.json")
	for set, want := range map[string]string{
		"a.txt": "", "a.txt src/new.go AGENTS.md": "", "new/deep/x": "", "src/HEAD": "", "docs/objects/a docs/refs/b": "", "backup~1": "", "notes~1.txt": "",
		"a.txt sub/.git/config": "act on", "a.txt src/.mcp.json": "act on", "x/.CLAUDE/y": "act on", ".git./hooks/x": "act on",
		"CLAUDE~1/settings.json": "act on", "MCP~1.JSO": "act on", "CL3F2A~1/x": "act on", "ANTIGR~1/x": "act on",
		"alias/settings.json": "act on", "real/config.toml": "act on", "bare/config": "act on", "src/../.claude/x": "act on",
		"g/HEAD g/objects/a g/refs/b": "act on", "g/HEAD g/commondir": "act on", "half/HEAD half/objects/a": "act on",
		"out/new": "outside", "../outside/f": "outside", "/etc/passwd": "outside", "relative:a.txt": "not absolute",
		"nowhere": "determined", "nowhere/x": "determined", "loop/x": "determined", "a.txt/x": "determined",
		"linked": "more than one name", "plain.json": "more than one name", "src": "not an ordinary file",
	} {
		var paths []string
		for _, p := range strings.Fields(set) {
			switch {
			case strings.HasPrefix(p, "relative:"):
				p = p[9:]
			case !filepath.IsAbs(p):
				p = root + "/" + p
			}
			paths = append(paths, p)
		}
		if got := Set(root, paths); want == "" && got != "" || want != "" && !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", set, got, want)
		}
	}
	if got := Set(root, []string{root + "/flink"}); got != "" { // a link inside the project to an ordinary file
		t.Errorf("flink: %q", got)
	}
}

func TestAgentInstructionsCountAsRunningLater(t *testing.T) {
	for _, p := range []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md", "web/agents.md"} {
		if !Runs(p) {
			t.Errorf("%s gives no warning", p)
		}
	}
}
