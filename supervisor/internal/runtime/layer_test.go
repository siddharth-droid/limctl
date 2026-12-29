//go:build linux

package runtime

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// describe lists a tree completely: kind, permissions, target or content.
func describe(t *testing.T, dir string) string {
	var b strings.Builder
	must(t, filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		must(t, err)
		rel, _ := filepath.Rel(dir, p)
		if rel == ".git" {
			return filepath.SkipDir
		}
		fi, err := e.Info()
		must(t, err)
		fmt.Fprintf(&b, "%s %v", rel, fi.Mode())
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			l, _ := os.Readlink(p)
			b.WriteString(" -> " + l)
		case fi.Mode().IsRegular():
			c, _ := os.ReadFile(p)
			fmt.Fprintf(&b, " %q", c)
		}
		b.WriteString("\n")
		return nil
	}))
	return b.String()
}

// Keeping a layer must leave the workspace exactly as if the command had run in it.
func TestKeepingChangesEqualsRunningDirectly(t *testing.T) {
	d := commandDriver(t)
	r := rand.New(rand.NewSource(11))
	name := func() string {
		p := []string{"a", "b", "c", "d x", "é"}[r.Intn(5)]
		for r.Intn(2) == 0 {
			p += "/" + []string{"a", "b", "c"}[r.Intn(3)]
		}
		return "'" + p + "'"
	}
	step := func() string {
		x, y := name(), name()
		// Copying a folder into itself gives one of two results even without limctl: cp goes by inode numbers.
		for strings.HasPrefix(y, strings.TrimSuffix(x, "'")) {
			y = name()
		}
		return []string{
			"echo " + fmt.Sprint(r.Intn(1000)) + " > " + x, "echo more >> " + x, "mkdir -p " + x, "rm -rf " + x, "mv " + x + " " + y, "cp -a " + x + " " + y, "ln -s " + y + " " + x, "ln -sfn /nowhere " + x,
			"chmod 7" + fmt.Sprint(r.Intn(8)) + "0 " + x, "rm -rf " + x + " && mkdir " + x + " && echo again > " + x + "/a", "ln " + x + " " + y, "truncate -s 0 " + x, "rmdir " + x, "touch " + x, "find . -path ./.git -prune -o -name c -print0 | xargs -0 rm -rf",
		}[r.Intn(15)]
	}
	for round := range 10 {
		f := newFixture(t)
		twin := f.root + "/twin"
		seed := make([]string, 25)
		for i := range seed {
			seed[i] = step()
		}
		host := func(dir string, script []string) {
			c := exec.Command("bash", "--noprofile", "--norc", "-c", "umask 022; "+strings.Join(script, "; "))
			c.Dir = dir
			_ = c.Run()
		}
		host(f.repo, seed)
		if out, err := exec.Command("cp", "-a", f.repo, twin).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		// Several commands in a row, each building on what the last one left.
		for range 3 {
			script := make([]string, 1+r.Intn(12))
			for i := range script {
				script[i] = step()
			}
			host(twin, script)
			sandboxed(t, d, f.repo, "umask 022; "+strings.Join(script, "; "))
			if got, want := describe(t, f.repo), describe(t, twin); got != want {
				t.Fatalf("round %d differs after:\n%s\n--- kept\n%s\n--- direct\n%s", round, strings.Join(script, "\n"), got, want)
			}
		}
	}
}

func TestReplacedDirectoriesLoseTheirOldFiles(t *testing.T) {
	d := commandDriver(t)
	f := newFixture(t)
	must(t, os.MkdirAll(f.repo+"/dir/old/deep", 0o755))
	must(t, os.WriteFile(f.repo+"/dir/old/deep/f", []byte("old"), 0o644))
	must(t, os.WriteFile(f.repo+"/dir/both", []byte("old"), 0o644))
	sandboxed(t, d, f.repo, "rm -rf dir && mkdir dir && echo new > dir/both")
	if got := run(t, "find", f.repo+"/dir", "-mindepth", "1", "-printf", "%P "); got != "both " {
		t.Errorf("left in the directory: %s", got)
	}
	if b, _ := os.ReadFile(f.repo + "/dir/both"); string(b) != "new\n" {
		t.Errorf("both: %q", b)
	}
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	must(t, err)
	return string(out)
}

func TestFilesThatRunByThemselvesAreNotKept(t *testing.T) {
	d := commandDriver(t)
	f := newFixture(t)
	mustWrite := func(p, s string) {
		must(t, os.MkdirAll(filepath.Dir(f.repo+"/"+p), 0o755))
		must(t, os.WriteFile(f.repo+"/"+p, []byte(s), 0o644))
	}
	// What the user already has must neither change nor disappear.
	mustWrite(".claude/settings.json", "mine")
	mustWrite("old/.git/config", "mine")
	mustWrite("old/.git/HEAD", "ref: refs/heads/main\n")
	mustWrite("old/file", "x")
	mustWrite("settings-dir/hooks.json", "mine")
	must(t, os.Symlink("settings-dir", f.repo+"/.codex"))
	for _, d := range []string{"bare/objects", "bare/refs"} {
		must(t, os.MkdirAll(f.repo+"/"+d, 0o755))
	}
	mustWrite("bare/HEAD", "ref: refs/heads/main\n")
	mustWrite("bare/config", "mine")
	before := describe(t, f.repo)

	c, err := d.Shell(t.Context(), f.repo, `set +e
mkdir -p sub/.git new/deep/.claude .agents; printf '[core]\n fsmonitor=x\n' > sub/.git/config; echo 'ref: x' > sub/.git/HEAD
echo x > .mcp.json; echo x > new/deep/.claude/settings.json; echo x > .claude/settings.json; echo x > .claude/settings.local.json; echo x > .agents/hooks.json
echo x > settings-dir/hooks.json; echo 'gitdir: ../sub' > pointer; mkdir ptr; echo 'gitdir: ../plain' > ptr/.git; echo x > .Claude; echo x > .MCP.json
mkdir -p plain/objects plain/refs; echo 'ref: refs/heads/main' > plain/HEAD; printf '[core]\n fsmonitor=x\n' > plain/config; echo keep > plain/note
mkdir half; echo 'ref: refs/heads/main' > half/HEAD; echo ../sub > half/commondir
echo x > bare/config; mkdir bare/hooks; echo x > bare/hooks/post-commit
rm -rf old; mv .claude moved; mkfifo pipe; python3 -c 'import os;os.chmod("/tmp",0o777)'
cat .mcp.json; echo fine > ok.txt; cp /usr/bin/true tool; chmod 4755 tool`)
	must(t, err)
	must(t, c.Start())
	if !c.Began() {
		t.Fatal("did not start")
	}
	_ = c.Wait()
	if got := describe(t, f.repo); got != before {
		t.Error("the workspace changed before anything was kept")
	}
	kept, err := c.Layer.Keep("")
	must(t, err)
	must(t, c.Layer.Discard())
	blocked := strings.Join(kept.Blocked, "\n") + "\n"
	for _, want := range []string{"sub/.git", ".mcp.json", ".MCP.json", ".Claude", "new/deep/.claude", ".agents", "settings-dir", "ptr/.git", "plain/HEAD", "half/HEAD", "bare/config", "bare/hooks", "old/.git"} {
		if !strings.Contains("\n"+blocked, "\n"+want+"\n") {
			t.Errorf("%s is not reported as blocked", want)
		}
	}
	for _, p := range []string{"sub/.git", ".mcp.json", ".MCP.json", ".Claude", "new", ".agents", "ptr/.git", "plain/HEAD", "plain/objects", "half/HEAD", "half/commondir", "bare/hooks", ".claude/settings.local.json", "moved/settings.json.x", "pipe"} {
		if _, err := os.Lstat(f.repo + "/" + p); err == nil {
			t.Errorf("%s reached the workspace", p)
		}
	}
	for _, p := range []string{".claude/settings.json", "old/.git/config", "settings-dir/hooks.json", "bare/config"} {
		if b, _ := os.ReadFile(f.repo + "/" + p); string(b) != "mine" {
			t.Errorf("%s is now %q", p, b)
		}
	}
	for p, want := range map[string]string{"ok.txt": "fine\n", "plain/note": "keep\n"} {
		if b, _ := os.ReadFile(f.repo + "/" + p); string(b) != want {
			t.Errorf("%s: %q", p, b)
		}
	}
	if fi, err := os.Stat(f.repo + "/tool"); err != nil || fi.Mode()&os.ModeSetuid != 0 || fi.Mode().Perm() != 0o755 {
		t.Errorf("tool: %v %v", fi, err)
	}
	if fi, _ := os.Stat(f.repo + "/old/file"); fi != nil {
		t.Error("an ordinary file next to a protected one was not deleted")
	}
	if left, _ := filepath.Glob(f.repo + "/.limctl-*"); len(left) != 0 {
		t.Errorf("placeholders left behind: %v", left)
	}
}

// A link that appears in the workspace while changes are kept must not lead them elsewhere.
func TestKeepNeverFollowsLinks(t *testing.T) {
	f := newFixture(t)
	l, err := newLayer(layers(t), f.repo)
	must(t, err)
	must(t, os.MkdirAll(l.dir+"/up/dir/sub", 0o755))
	must(t, os.WriteFile(l.dir+"/up/dir/sub/f", []byte("x"), 0o644))
	must(t, os.WriteFile(l.dir+"/up/file", []byte("x"), 0o644))
	must(t, os.Symlink(f.outside, f.repo+"/dir"))
	must(t, os.Symlink(f.outside+"/victim", f.repo+"/file"))
	must(t, os.WriteFile(f.outside+"/victim", []byte("safe"), 0o644))
	_, err = l.Keep("")
	must(t, err)
	if b, _ := os.ReadFile(f.outside + "/victim"); string(b) != "safe" {
		t.Errorf("victim: %q", b)
	}
	if _, err := os.Lstat(f.outside + "/sub"); err == nil {
		t.Error("wrote through a link")
	}
}

func TestLimitsAreKept(t *testing.T) {
	d := commandDriver(t)
	// Skip only where systemd itself cannot do it. Our own mistakes must fail.
	if out, err := exec.Command("systemd-run", "--user", "--scope", "--quiet", "--collect", "-p", "MemoryMax=100M", "true").CombinedOutput(); err != nil {
		t.Skipf("systemd-run cannot limit anything here: %v %s", err, out)
	}
	must(t, DefaultLimits.Check(t.Context()))
	if (Limits{MemoryMB: 1 << 30, Processes: 1 << 30}).Check(t.Context()) == nil {
		t.Error("limits that were not applied were reported as applied")
	}
	d.Limits = Limits{MemoryMB: 200, Processes: 60}
	f := newFixture(t)
	hog := `python3 -c 'x=bytearray(500<<20); print("GOT", len(x))'; echo "after $?"`
	forks := `python3 - <<'P'
import os,time
n=0
try:
    for _ in range(300):
        if os.fork()==0: time.sleep(3); os._exit(0)
        n+=1
except OSError: pass
print("FORKED", n)
P`
	free := d
	free.Limits = Limits{}
	if out, _, _ := sandboxed(t, free, f.repo, hog+"; "+forks); !strings.Contains(out, "GOT") || !strings.Contains(out, "FORKED 300") {
		t.Fatalf("without limits: %s", out)
	}
	if out, _, began := sandboxed(t, d, f.repo, hog); !began || strings.Contains(out, "GOT 5") || !strings.Contains(out, "after 137") {
		t.Errorf("memory: began %v, %s", began, out)
	}
	if out, _, _ := sandboxed(t, d, f.repo, forks); !strings.Contains(out, "FORKED") || strings.Contains(out, "FORKED 300") {
		t.Errorf("processes: %s", out)
	}
	// Limits that cannot be set must stop the command, not be dropped.
	t.Setenv("XDG_RUNTIME_DIR", "/nonexistent")
	if out, _, began := sandboxed(t, d, f.repo, "touch ran"); began {
		t.Errorf("ran without its limits: %s", out)
	}
}
