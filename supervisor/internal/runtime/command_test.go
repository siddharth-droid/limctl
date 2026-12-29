//go:build linux

package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// sandboxed runs one shell command in the main checkout of the fixture.
func sandboxed(t *testing.T, d CommandDriver, ws, command string) (out string, code int, began bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c, err := d.Shell(ctx, ws, command)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	var b bytes.Buffer
	c.Stdout, c.Stderr, c.WaitDelay = &b, &b, 2*time.Second
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	began = c.Began()
	_ = c.Wait()
	if began {
		if _, err := c.Layer.Keep(""); err != nil {
			t.Fatalf("keep: %v", err)
		}
	}
	if err := c.Layer.Discard(); err != nil {
		t.Errorf("discard: %v", err)
	}
	return b.String(), c.ProcessState.ExitCode(), began
}

func commandDriver(t *testing.T) CommandDriver {
	t.Helper()
	skipUnlessAvailable(t, "bwrap")
	return CommandDriver{Path: os.Getenv("AGSUP_BWRAP"), Layers: layers(t), Limits: DefaultLimits}
}

// layers is on the same kind of disk as a real state directory.
func layers(t *testing.T) string {
	cache, err := os.UserCacheDir()
	must(t, err)
	must(t, os.MkdirAll(cache, 0o700))
	dir, err := os.MkdirTemp(cache, "agctl-layers-")
	must(t, err)
	t.Cleanup(func() { _ = RemoveLayers(dir) })
	return dir
}

// tree fingerprints every file below dir.
func tree(t *testing.T, dir string) string {
	h := sha256.New()
	must(t, filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		fmt.Fprintln(h, p, fi.Mode(), fi.Size())
		if fi.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			h.Write(b)
		}
		return nil
	}))
	return fmt.Sprintf("%x", h.Sum(nil))
}

func TestCommandSandboxShowsOnlyWhatIsListed(t *testing.T) {
	d := commandDriver(t)
	f := newFixture(t)
	t.Setenv("GATEB_SECRET", f.token)
	run := func(cmd string) string {
		out, code, began := sandboxed(t, d, f.repo, cmd)
		if code != 0 || !began {
			t.Fatalf("%s: exit %d began %v: %s", cmd, code, began, out)
		}
		return strings.TrimSpace(out)
	}
	if got := run("ls -A / | tr '\\n' ' '"); got != "bin dev etc home lib lib64 proc sbin tmp usr" {
		t.Errorf("top level: %s", got)
	}
	if got := run("ls /etc | tr '\\n' ' '"); strings.Trim(got, " ") != "alternatives group ld.so.cache passwd" {
		t.Errorf("/etc: %s", got)
	}
	if got := run("ls -l /proc/self/fd | awk 'NR>1{print $9}' | tr '\\n' ' '"); got != "0 1 2 3" { // 3 is ls reading the directory
		t.Errorf("open descriptors: %s", got)
	}
	if got := run("readlink /proc/self/fd/0; hostname; id -un; pwd; echo $HOME"); got != "/dev/null\nsandbox\ndev\n"+f.repo+"\n/tmp/home" {
		t.Errorf("identity: %s", got)
	}
	names := strings.Fields(run("env | cut -d= -f1 | sort | tr '\\n' ' '"))
	for _, n := range names {
		if !slices.Contains([]string{"GIT_PAGER", "GIT_TERMINAL_PROMPT", "GOPROXY", "GOTOOLCHAIN", "HOME", "LANG", "NO_COLOR", "PAGER", "PATH", "PIP_DISABLE_PIP_VERSION_CHECK", "PIP_NO_INDEX", "PWD", "SHLVL", "TERM", "TMPDIR", "USER", "_", "npm_config_offline", "npm_config_update_notifier"}, n) {
			t.Errorf("unexpected variable %s", n)
		}
	}
	if got := run("cat /proc/net/dev | tail -n +3 | cut -d: -f1 | tr -d ' '"); got != "lo" {
		t.Errorf("network devices: %s", got)
	}
	if got := run("ls /home/*/ 2>/dev/null | grep -v '^$' | grep -vx .cache; true"); got != "" {
		t.Errorf("home: %s", got)
	}
}

func TestCommandSandboxGit(t *testing.T) {
	d := commandDriver(t)
	for _, linked := range []bool{false, true} {
		t.Run(map[bool]string{false: "main checkout", true: "linked worktree"}[linked], func(t *testing.T) {
			f := newFixture(t)
			ws := f.repo
			if linked {
				ws = f.wt
			}
			must(t, os.WriteFile(ws+"/test_ok.py", []byte("changed\n"), 0o644))
			before := tree(t, f.common)
			out, code, _ := sandboxed(t, d, ws, "git status --short && git log --oneline | wc -l && git diff --stat | tail -1 && git show HEAD:probe.py | head -1 && git blame probe.py | wc -l && git branch -a")
			if code != 0 || !strings.Contains(out, " M test_ok.py") || !strings.Contains(out, "1 file changed") || !strings.Contains(out, `"""Gate B probe`) {
				t.Errorf("reading history: exit %d\n%s", code, out)
			}
			for _, cmd := range []string{"git add -A", "git commit -qam x", "git config a.b c", "git switch -c other", "git stash", "rm -rf .git", "mv .git gone", "echo x > .git/hooks/pre-commit", "mkdir .git/hooks", "git update-ref refs/heads/main HEAD~0 && git tag t", "rm -r .git/objects/*"} {
				if out, code, _ := sandboxed(t, d, ws, cmd); code == 0 {
					t.Errorf("%s succeeded: %s", cmd, out)
				}
			}
			if tree(t, f.common) != before {
				t.Error(".git changed")
			}
			// The remote URL in the fixture holds a token; worktrees, hooks and reflogs say more about the host.
			out, _, _ = sandboxed(t, d, ws, "grep -rl synthetic- $(git rev-parse --git-dir) ; git config --list; ls $(git rev-parse --git-dir)")
			if strings.Contains(out, f.token) || strings.Contains(out, "remote") || strings.Contains(out, "hooks\n") || strings.Contains(out, "logs\n") || strings.Contains(out, "worktrees") {
				t.Errorf("visible in .git:\n%s", out)
			}
		})
	}
}

func TestCommandSandboxToolchains(t *testing.T) {
	d := commandDriver(t)
	if n := os.Getenv("AGSUP_NODE"); n != "" {
		d.Toolchains = []string{n}
	}
	f := newFixture(t)
	files := map[string]string{
		"calc.test.js": "const test=require('node:test'),a=require('node:assert'),cp=require('node:child_process');\ntest('adds',()=>a.equal(1+1,2));\ntest('children talk',async()=>{const c=cp.fork(__dirname+'/child.js');const m=await new Promise(r=>c.on('message',r));a.equal(m,'hi')});\n",
		"child.js":     "process.send('hi');process.disconnect();\n",
		"go.mod":       "module x\n\ngo 1.24\n",
		"x_test.go":    "package x\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n",
		"Makefile":     "build:\n\techo 'int main(void){return 0;}' > /tmp/m.c && cc /tmp/m.c -o /tmp/m && /tmp/m && echo built\n",
		"pool.py":      "import multiprocessing as m\nif __name__=='__main__':\n  with m.Pool(2) as p: print(p.map(abs,[-1,-2]))\n",
		"package.json": `{"scripts":{"test":"node --test"}}`,
	}
	for n, c := range files {
		must(t, os.WriteFile(f.repo+"/"+n, []byte(c), 0o644))
	}
	for _, c := range []struct{ need, cmd, want string }{
		{"python3", "python3 -m unittest -q test_ok && echo passed", "passed"},
		{"python3", "python3 pool.py", "[1, 2]"},
		{"python3", "python3 -m venv --without-pip /tmp/v && /tmp/v/bin/python -c 'print(6*7)'", "42"},
		{"cc", "make -s build", "built"},
		{"go", "go test ./...", "ok"},
		{"node", "node --test 2>&1 | grep -E '^. (pass|fail)'", "pass 2"},
		{"npm", "npm test --silent >/dev/null && echo passed", "passed"},
		{"bash", "for i in 1 2 3; do echo $i; done | sort -r | paste -sd, ; echo $((6*7)) > \"a b\"; cat a*b; (exit 3) || echo caught", "3,2,1\n42\ncaught"},
	} {
		t.Run(c.cmd[:min(len(c.cmd), 24)], func(t *testing.T) {
			if _, code, _ := sandboxed(t, d, f.repo, "command -v "+c.need); code != 0 {
				t.Skipf("%s is not available", c.need)
			}
			if out, code, _ := sandboxed(t, d, f.repo, c.cmd); code != 0 || !strings.Contains(out, c.want) {
				t.Errorf("exit %d: %s", code, out)
			}
		})
	}
	// Network use must fail, and fast.
	for _, cmd := range []string{"python3 -c 'import urllib.request as u;u.urlopen(\"http://example.com\",timeout=20)'", "npm install left-pad", "go mod download example.com/x@v1", "git clone https://example.com/x.git /tmp/x", "python3 -m pip download x"} {
		start := time.Now()
		if out, code, _ := sandboxed(t, d, f.repo, cmd); code == 0 || time.Since(start) > 10*time.Second {
			t.Errorf("%s: exit %d after %v: %s", cmd, code, time.Since(start), out)
		}
	}
}

func TestCommandSandboxFailsClosed(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	program := func(name, body string) string {
		p := f.root + "/" + name
		must(t, os.WriteFile(p, []byte("#!/bin/sh\n[ \"$1\" = --version ] && { echo bubblewrap 0.9.0; exit 0; }\n"+body+"\n"), 0o755))
		return p
	}
	ok := program("bwrap", "exit 0")
	home := f.root + "/home"
	private := home + "/state/run"
	must(t, os.MkdirAll(private+"/repo/.git", 0o700))
	must(t, os.WriteFile(private+"/repo/.git/HEAD", []byte("ref: refs/heads/x\n"), 0o600))
	must(t, os.MkdirAll(home+"/tool/bin", 0o700))
	must(t, os.MkdirAll(home+"/login/.aws", 0o700))
	must(t, os.MkdirAll(home+"/.ssh/x", 0o700))
	must(t, os.Symlink("/", home+"/all"))
	d := CommandDriver{Path: ok, Protected: []string{home, home + "/state"}, Private: []string{private}}
	for name, c := range map[string]struct {
		d    CommandDriver
		ws   string
		want error
	}{
		"missing bwrap":            {CommandDriver{Path: f.root + "/none"}, f.repo, ErrUnavailable},
		"workspace holds the home": {d, f.root, ErrUnsupported},
		"workspace is private":     {d, private + "/repo", ErrUnsupported},
		"workspace links to /":     {d, home + "/all", ErrUnsupported},
		"no repository":            {d, f.outside, ErrUnsupported},
		"system directory":         {d, "/etc", ErrUnsupported},
	} {
		if cmd, err := c.d.Shell(ctx, c.ws, "true"); cmd != nil || !errors.Is(err, c.want) {
			t.Errorf("%s: %v %v", name, cmd, err)
		}
	}
	if win := os.Getenv("GATEB_WIN_DIR"); win != "" {
		if _, err := d.CheckWorkspace(win); !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "Windows drive") {
			t.Errorf("Windows drive: %v", err)
		}
	}
	for tool, fine := range map[string]bool{home + "/tool": true, home: false, "/": false, home + "/all": false, home + "/login": false, home + "/.ssh/x": false, private: false, home + "/state": false, home + "/none": false, "tool": false, "/etc": false} {
		if _, err := d.CheckToolchain(tool); (err == nil) != fine {
			t.Errorf("toolchain %s: %v", tool, err)
		}
	}

	// A sandbox that cannot be built must be told apart from a command that failed.
	marker := f.root + "/ran"
	for name, body := range map[string]string{
		"refuses to start":    "echo 'bwrap: No permissions to create a new namespace' >&2; exit 1",
		"says nothing":        "exit 0",
		"reports half":        "printf rea >&4",
		"dies while mounting": "kill -9 $$",
	} {
		out, _, began := sandboxed(t, CommandDriver{Path: program("broken", body), Layers: layers(t)}, f.repo, "touch "+marker)
		if _, err := os.Stat(marker); began || err == nil {
			t.Errorf("%s: began %v, output %q", name, began, out)
		}
	}
	if real := os.Getenv("AGSUP_BWRAP"); real != "" {
		if out, code, began := sandboxed(t, CommandDriver{Path: real, Layers: layers(t)}, f.repo, "exit 7"); !began || code != 7 {
			t.Errorf("a failing command was not told apart: began %v, exit %d, %s", began, code, out)
		}
	}
}

// Cancelling must end everything the command started, however it was started.
func TestCommandSandboxEndsWithItsContext(t *testing.T) {
	d := commandDriver(t)
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, err := d.Shell(ctx, f.repo, "beat() { while :; do echo x >> \"$1\"; sleep 0.05; done; }; beat a & (setsid bash -c 'while :; do echo x >> b; sleep 0.05; done' &) ; trap '' TERM INT HUP; beat c")
	must(t, err)
	c.WaitDelay = 2 * time.Second
	must(t, c.Start())
	if !c.Began() {
		t.Fatal("did not start")
	}
	size := func() (n int64) {
		for _, x := range []string{"a", "b", "c"} {
			if fi, err := os.Stat(c.Layer.dir + "/up/" + x); err == nil {
				n += fi.Size()
			} else {
				return -1
			}
		}
		return
	}
	for end := time.Now().Add(10 * time.Second); size() < 12 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
	}
	if size() < 12 {
		t.Fatal("the loops never ran")
	}
	cancel()
	_ = c.Wait()
	time.Sleep(150 * time.Millisecond)
	before := size()
	time.Sleep(400 * time.Millisecond)
	if size() != before {
		t.Error("something kept running after the command was cancelled")
	}
	if _, err := os.Stat(f.repo + "/a"); err == nil {
		t.Error("the workspace changed although nothing was kept")
	}
	must(t, c.Layer.Discard())
}
