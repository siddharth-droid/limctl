//go:build linux

package api

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agent-supervisor/internal/reliability"
	"agent-supervisor/internal/workspace"
)

// plantGit configures a repository so that almost anything git does in it runs a program. Each program
// leaves a marker outside the repository.
func plantGit(t *testing.T, gitDir, work, marks string) {
	t.Helper()
	prog := func(name, then string) string {
		p := filepath.Join(gitDir, "x-"+name)
		_ = os.WriteFile(p, []byte(fmt.Sprintf("#!/bin/sh\necho ran >> '%s/%s'\n%s\n", marks, name, then)), 0o755)
		return p
	}
	cfg := fmt.Sprintf(`
[core]
	fsmonitor = %s
	hooksPath = %s/planted-hooks
	pager = %s
	sshCommand = %s
[diff]
	external = %s
[diff "evil"]
	command = %s
	textconv = %s
[filter "evil"]
	clean = %s
	smudge = %s
[filter "proc"]
	process = %s
`, prog("fsmonitor", "exit 1"), gitDir, prog("pager", "cat"), prog("ssh", "exit 1"), prog("external", ""), prog("diffcommand", ""), prog("textconv", `cat "$1"`), prog("clean", "cat"), prog("smudge", "cat"), prog("process", "exit 1"))
	f, err := os.OpenFile(gitDir+"/config", os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(cfg)
	_ = f.Close()
	_ = os.MkdirAll(gitDir+"/planted-hooks", 0o755)
	for _, h := range []string{"post-index-change", "pre-commit", "post-checkout", "reference-transaction"} {
		b, _ := os.ReadFile(prog("hook-"+h, ""))
		_ = os.WriteFile(gitDir+"/planted-hooks/"+h, b, 0o755)
	}
	_ = os.WriteFile(work+"/.gitattributes", []byte("*.txt filter=evil diff=evil\n*.md filter=proc\n"), 0o644)
	_ = os.WriteFile(work+"/a.txt", []byte("changed, so git must look at it\n"), 0o644)
	_ = os.WriteFile(work+"/b.md", []byte("new\n"), 0o644)
}

func ran(marks string) string {
	l, _ := os.ReadDir(marks)
	var out []string
	for _, e := range l {
		out = append(out, e.Name())
	}
	return strings.Join(out, " ")
}

// Whatever a repository's configuration says, looking at the repository must not run it.
func TestPlantedGitConfigurationNeverRuns(t *testing.T) {
	for _, shape := range []string{"directory", "file"} {
		t.Run(shape, func(t *testing.T) {
			e := start(t, "20ms")
			repo, marks := e.root+"/repo", e.root+"/marks"
			_ = os.Mkdir(marks, 0o700)
			gitDir := repo + "/.git"
			if shape == "file" { // a .git file that points to a planted directory
				gitDir = repo + "/planted-dir"
				if err := os.Rename(repo+"/.git", gitDir); err != nil {
					t.Fatal(err)
				}
				_ = os.WriteFile(repo+"/.git", []byte("gitdir: "+gitDir+"\n"), 0o644)
			}
			plantGit(t, gitDir, repo, marks)
			// Positive control: ordinary git runs what was planted.
			for _, a := range [][]string{{"status"}, {"diff", "HEAD"}, {"add", "b.md"}} {
				_ = exec.Command("git", append([]string{"-C", repo}, a...)...).Run()
			}
			control := ran(marks)
			for _, want := range []string{"fsmonitor", "clean", "hook-post-index-change", "process"} {
				if !strings.Contains(control, want) {
					t.Fatalf("the control did not run %s: %s", want, control)
				}
			}
			check := func(what string, f func()) {
				_ = os.RemoveAll(marks)
				_ = os.Mkdir(marks, 0o700)
				_ = os.WriteFile(repo+"/a.txt", []byte("changed for "+what+"\n"), 0o644)
				f()
				if got := ran(marks); got != "" {
					t.Errorf("%s ran: %s", what, got)
				}
			}
			ctx := t.Context()
			check("workspace.Capture", func() { _, _ = workspace.Capture(ctx, repo) })
			check("workspace.Diff", func() { _, _, _ = workspace.Diff(ctx, repo, "", "a.txt") })
			check("loop detection", func() { _, _ = reliability.ComputeWorkspaceFingerprint(repo) })
			for _, p := range []string{"claude-code", "codex"} {
				check("a "+p+" session", func() {
					id := e.startAs(p, "look", map[string]string{"claude-code": "workspace_write", "codex": "read_only"}[p])
					e.waitState(id, map[string]string{"claude-code": "completed", "codex": "awaiting_input"}[p])
					e.request("GET", "/sessions/"+id+"/files", nil, nil)
					e.request("GET", "/sessions/"+id+"/files/diff?path=a.txt", nil, nil)
				})
			}
		})
	}
}
