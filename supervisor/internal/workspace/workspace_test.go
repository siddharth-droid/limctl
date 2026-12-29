package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func repo(t *testing.T) (string, func(name, text string), func(args ...string)) {
	t.Helper()
	outer := t.TempDir()
	root := filepath.Join(outer, "repo")
	_ = os.WriteFile(filepath.Join(outer, "secret"), []byte("outside-secret\n"), 0o600)
	_ = os.Mkdir(root, 0o755)
	write := func(name, text string) {
		t.Helper()
		p := filepath.Join(root, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", root, "-c", "user.name=T", "-c", "user.email=t@example.invalid"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	write("a.txt", "one\ntwo\nthree\n")
	write("gone.txt", "x\n")
	write("dirty.txt", "clean\n")
	write(".gitignore", "ignored/\n")
	git("add", "-A")
	git("commit", "-q", "-m", "init")
	return root, write, git
}

func find(list []Change, path string) *Change {
	for i := range list {
		if list[i].Path == path {
			return &list[i]
		}
	}
	return nil
}

func TestChangesAndDiffs(t *testing.T) {
	ctx := context.Background()
	root, write, git := repo(t)
	write("dirty.txt", "edited by the user before\n")
	b, err := Capture(ctx, root)
	if err != nil || len(b.Dirty) != 1 {
		t.Fatalf("%+v %v", b, err)
	}
	write("a.txt", "one\nTWO\nthree\n")
	write("new dir/ünï \"x\".txt", "n1\nn2\n")
	write("ignored/x", "no")
	write("bin", "a\x00b")
	_ = os.Remove(filepath.Join(root, "gone.txt"))
	_ = os.Symlink(filepath.Join(root, "..", "secret"), filepath.Join(root, "link"))
	write("committed.txt", "c\n")
	git("add", "committed.txt")
	git("commit", "-q", "-m", "agent commit") // committed work since the start still counts as a change

	list, _, more, err := Changes(ctx, root, b.Head)
	if err != nil || more {
		t.Fatal(err)
	}
	for path, want := range map[string]Change{
		"a.txt": {Action: "modify", Added: 1, Removed: 1}, "gone.txt": {Action: "delete", Removed: 1}, "committed.txt": {Action: "create", Added: 1},
		"new dir/ünï \"x\".txt": {Action: "create", Added: 2, Untracked: true}, "bin": {Action: "create", Binary: true, Untracked: true}, "link": {Action: "create", Binary: true, Untracked: true},
		"dirty.txt": {Action: "modify", Added: 1, Removed: 1},
	} {
		want.Path = path
		if got := find(list, path); got == nil || *got != want {
			t.Errorf("%s: got %+v want %+v", path, got, want)
		}
	}
	if len(list) != 7 {
		t.Errorf("unexpected files: %+v", list)
	}
	if !b.Unchanged(root, "dirty.txt") || b.Unchanged(root, "a.txt") {
		t.Error("baseline comparison")
	}
	write("dirty.txt", "and then by someone else\n")
	if b.Unchanged(root, "dirty.txt") {
		t.Error("a later edit must not hide behind the earlier one")
	}

	if d, _, err := Diff(ctx, root, b.Head, "a.txt"); err != nil || d != "@@ -1,3 +1,3 @@\n one\n-two\n+TWO\n three\n" {
		t.Errorf("diff %q %v", d, err)
	}
	if d, _, err := Diff(ctx, root, b.Head, "new dir/ünï \"x\".txt"); err != nil || d != "@@ -0,0 +1,2 @@\n+n1\n+n2\n" {
		t.Errorf("diff %q %v", d, err)
	}
	if d, _, _ := Diff(ctx, root, b.Head, "link"); strings.Contains(d, "outside-secret") {
		t.Error("followed a link out of the workspace")
	}
	for _, p := range []string{"../secret", "/etc/passwd", "ignored/x", ".git/config", ":(top)a.txt", "--output=x", "*"} {
		if d, _, err := Diff(ctx, root, b.Head, p); err == nil {
			t.Errorf("%s: %q", p, d)
		}
	}
}

func TestReadingChangesRunsNothingFromTheWorkspace(t *testing.T) {
	ctx := context.Background()
	root, write, git := repo(t)
	marker := filepath.Join(root, "..", "ran")
	write("evil.sh", "#!/bin/sh\ntouch '"+marker+"'\ncat\n")
	_ = os.Chmod(filepath.Join(root, "evil.sh"), 0o755)
	evil := filepath.Join(root, "evil.sh")
	write(".gitattributes", "*.txt diff=evil\n")
	for _, k := range []string{"diff.external", "diff.evil.command", "diff.evil.textconv", "core.fsmonitor", "core.pager"} {
		git("config", k, evil)
	}
	write("a.txt", "changed\n")
	if _, _, _, err := Changes(ctx, root, ""); err != nil {
		t.Fatal(err)
	}
	if d, _, err := Diff(ctx, root, "", "a.txt"); err != nil || !strings.Contains(d, "+changed") {
		t.Fatalf("%q %v", d, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a program from the workspace's git configuration ran")
	}
}
