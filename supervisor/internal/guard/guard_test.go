package guard

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTarget(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	for _, d := range []string{"src", ".claude", "real", "bare/objects", "bare/refs"} {
		_ = os.MkdirAll(root+"/"+d, 0o755)
	}
	_ = os.Symlink(".claude", root+"/alias")
	_ = os.Symlink("real", root+"/.codex")
	_ = os.Symlink(".gemini", root+"/later")
	for p, want := range map[string]bool{
		"a.txt": false, "src/new/deep/a.go": false, ".gitignore": false, ".github/workflows/x.yml": false, "claude.md": false, "docs/git.md": false, "HEAD": false, "src/HEAD": false,
		".git/config": true, "src/.git": true, "src/.GIT/x": true, "GIT~1/config": true, ".git./config": true, ".claude/settings.json": true, "x/.Claude/y": true, ".mcp.json": true, "src/.MCP.JSON": true, ".codex/config.toml": true,
		"alias/settings.json": true, "real/hooks.json": true, "later/x": true, "src/../.claude/x": true,
		"bare/HEAD": true, "bare/note": false,
	} {
		if got := Target(root, root+"/"+p); got != want {
			t.Errorf("%s: %v", p, got)
		}
	}
	_ = os.WriteFile(root+"/bare/HEAD", nil, 0o644)
	if !Target(root, root+"/bare/config") || !Target(root, "relative/.git/x") {
		t.Error("an existing git directory, or a relative path, was missed")
	}
}

func TestRuns(t *testing.T) {
	for p, want := range map[string]bool{".vscode/tasks.json": true, ".envrc": true, "web/package.json": true, "Makefile": true, "rules.mk": true, ".husky/pre-commit": true, "src/main.go": false, "README.md": false, "package.json.txt": false} {
		if Runs(p) != want {
			t.Errorf("%s: %v", p, !want)
		}
	}
}
