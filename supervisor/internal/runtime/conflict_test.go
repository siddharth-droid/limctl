//go:build linux

package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// overlayed runs script in the layer of a workspace, and edit on the workspace itself once script has written the
// file /tmp/ready... that is, after its changes were made and before it ends.
func overlayed(t *testing.T, d CommandDriver, ws, script string, edit func()) Changes {
	t.Helper()
	c, err := d.Shell(t.Context(), ws, "set -e\n"+script+"\nset +e; echo READY; read -r _ < <(sleep 30) & wait %1 2>/dev/null; true")
	must(t, err)
	out, err := c.StdoutPipe()
	must(t, err)
	must(t, c.Start())
	if !c.Began() {
		t.Fatal("did not start")
	}
	buf, seen := make([]byte, 4096), ""
	for !strings.Contains(seen, "READY") {
		n, err := out.Read(buf)
		seen += string(buf[:n])
		if err != nil {
			t.Fatalf("the script failed: %s", seen)
		}
	}
	edit()
	_ = c.Process.Kill()
	_ = c.Wait()
	k, err := c.Layer.Keep("")
	must(t, err)
	must(t, c.Layer.Discard())
	return k
}

// Whatever changes in the workspace after a command started stays as it is, and every change of the command
// that was therefore not applied is named. Everything else is applied.
func TestWorkspaceChangesWinOverTheCommand(t *testing.T) {
	d := commandDriver(t)
	for _, c := range []struct {
		name, command, user string
		conflicts           string // paths
		after               string // of p, as describeShort shows it
	}{
		{"both edit", "echo cmd > p/file", "echo user > p/file", "p/file", "dir=x file=user"},
		{"both edit, same size and restored time", "echo cmd > p/file", "touch -r p/file ref; echo usr > p/file; touch -r ref p/file; rm ref", "p/file", "dir=x file=usr"},
		{"both edit, the user by renaming", "echo cmd > p/file", "echo user > p/n; mv p/n p/file", "p/file", "dir=x file=user"},
		{"command deletes, user edits", "rm p/file", "echo user >> p/file", "p/file", "dir=x file=old,user"},
		{"command edits, user deletes", "echo cmd > p/file", "rm p/file", "p/file", "dir=x"},
		{"both delete", "rm p/file", "rm p/file", "", "dir=x"},
		{"both create", "echo cmd > p/new", "echo user > p/new", "p/new", "dir=x file=old new=user"},
		{"user creates, command deletes everything", "rm -rf p/dir", "echo user > p/dir/mine", "p/dir/mine", "dir/mine=user file=old"},
		{"command deletes a folder, user edits in it", "rm -rf p/dir", "echo user > p/dir/x", "p/dir/x", "dir/x=user file=old"},
		{"command makes a folder anew, user edits in the old one", "rm -rf p/dir; mkdir p/dir; echo cmd > p/dir/y", "echo user > p/dir/x", "p/dir/x", "dir/x=user dir/y=cmd file=old"},
		{"command: file to folder, user edits", "rm p/file; mkdir p/file; echo cmd > p/file/in", "echo user > p/file", "p/file/in", "dir=x file=user"},
		{"command: folder to file, user edits in it", "rm -rf p/dir; echo cmd > p/dir", "echo user > p/dir/x", "p/dir", "dir/x=user file=old"},
		{"command: folder to file, user adds to it", "rm -rf p/dir; echo cmd > p/dir", "echo user > p/dir/z", "p/dir", "dir/x=x dir/z=user file=old"},
		{"user: file to folder, command edits", "echo cmd > p/file", "rm p/file; mkdir p/file; echo user > p/file/in", "p/file", "dir=x file/in=user"},
		{"user: file to folder, command deletes", "rm p/file", "rm p/file; mkdir p/file", "p/file", "dir=x file/"},
		{"user: folder to file, command adds to it", "echo cmd > p/dir/y; mkdir p/dir/deep; echo cmd > p/dir/deep/z", "rm -rf p/dir; echo user > p/dir", "p/dir/deep/z p/dir/y", "dir=user file=old"},
		{"user deletes the folder", "echo cmd > p/dir/y", "rm -rf p/dir", "p/dir/y", "file=old"},
		{"both create a folder", "mkdir p/n; echo cmd > p/n/a; echo cmd > p/n/b", "mkdir p/n; echo user > p/n/b", "p/n/b", "dir=x file=old n/a=cmd n/b=user"},
		{"user makes it a link", "echo cmd > p/file", "ln -sf /etc/hostname p/file", "p/file", "dir=x file->/etc/hostname"},
		{"command makes it a link, user edits", "ln -sf elsewhere p/file", "echo user > p/file", "p/file", "dir=x file=user"},
		{"both change permissions", "chmod 700 p/dir", "chmod 711 p/dir", "p/dir", "dir=x file=old"},
		{"user changes permissions only", "echo cmd > p/file", "chmod 600 p/file", "p/file", "dir=x file=old"},
		{"different files", "echo cmd > p/file; echo cmd > p/new", "echo user > p/other; echo user > p/dir/x", "", "dir/x=user file=cmd new=cmd other=user"},
		{"nobody else", "echo cmd > p/file; rm -rf p/dir; ln -s a p/l", "", "", "file=cmd l->a"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			sh := func(s string) {
				x := exec.Command("bash", "-ec", s)
				x.Dir = f.repo
				if out, err := x.CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
			}
			sh("mkdir -p p/dir; echo old > p/file; echo x > p/dir/x")
			k := overlayed(t, d, f.repo, c.command, func() { sh(c.user) })
			if got := strings.Join(k.Conflicts, " "); got != c.conflicts {
				t.Errorf("conflicts %q, want %q; %+v", got, c.conflicts, k)
			}
			if got := brief(t, f.repo+"/p"); got != strings.ReplaceAll(c.after, "dir=x", "dir/x=x") {
				t.Errorf("workspace: %s\nwant       %s", got, c.after)
			}
			for _, p := range append(slices.Clone(k.Written), k.Deleted...) {
				if slices.Contains(k.Conflicts, p) {
					t.Errorf("%s is reported both ways", p)
				}
			}
			if len(k.Failed) != 0 {
				t.Errorf("failed: %v", k.Failed)
			}
			if left, _ := filepath.Glob(f.repo + "/p/.agctl-*"); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

// brief lists a small tree in one line.
func brief(t *testing.T, dir string) string {
	var out []string
	must(t, filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		switch {
		case e.Type()&os.ModeSymlink != 0:
			l, _ := os.Readlink(p)
			out = append(out, rel+"->"+l)
		case e.IsDir():
			if in, _ := os.ReadDir(p); len(in) == 0 {
				out = append(out, rel+"/")
			}
		default:
			b, _ := os.ReadFile(p)
			out = append(out, rel+"="+strings.ReplaceAll(strings.TrimSpace(string(b)), "\n", ","))
		}
		return nil
	}))
	return strings.Join(out, " ")
}

func TestNestedReplacedDirectoriesLoseTheirOldFiles(t *testing.T) {
	d := commandDriver(t)
	f := newFixture(t)
	must(t, os.MkdirAll(f.repo+"/dir/sub/deep", 0o755))
	for _, p := range []string{"dir/top", "dir/sub/old", "dir/sub/deep/old"} {
		must(t, os.WriteFile(f.repo+"/"+p, []byte("old"), 0o644))
	}
	sandboxed(t, d, f.repo, "rm -rf dir && mkdir -p dir/sub/deep && echo new > dir/sub/deep/new")
	if got := brief(t, f.repo+"/dir"); got != "sub/deep/new=new" {
		t.Errorf("left: %s", got)
	}
}

// direct makes a layer by hand, for tests that do not need a sandbox.
func direct(t *testing.T, f *fixture, up map[string]string) *Layer {
	t.Helper()
	l, err := newLayer(layers(t), f.repo)
	must(t, err)
	for p, s := range up {
		must(t, os.MkdirAll(filepath.Dir(l.dir+"/up/"+p), 0o755))
		must(t, os.WriteFile(l.dir+"/up/"+p, []byte(s), 0o644))
	}
	return l
}

func at(t *testing.T, f func(point, path string)) {
	old := testStep
	testStep = f
	t.Cleanup(func() { testStep = old })
}

// An edit that lands between the comparison and the replacement must survive as well.
func TestEditsAtTheLastMomentSurvive(t *testing.T) {
	for _, c := range []struct{ point, edit string }{{"placing", "write"}, {"placing", "rename"}, {"placing", "delete"}, {"taking", "write"}, {"taking", "rename"}, {"placing", "create"}} {
		t.Run(c.point+" "+c.edit, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo + "/f"
			if c.edit != "create" {
				must(t, os.WriteFile(p, []byte("old"), 0o644))
			}
			l := direct(t, f, map[string]string{"f": "command"})
			if c.point == "taking" {
				must(t, os.Remove(l.dir+"/up/f"))
				if err := syscall.Mknod(l.dir+"/up/f", syscall.S_IFCHR, 0); err != nil { // a whiteout, as overlayfs makes them
					t.Skip("whiteouts cannot be made by hand here")
				}
			}
			at(t, func(point, path string) {
				if point != c.point || path != "f" {
					return
				}
				switch c.edit {
				case "write", "create":
					must(t, os.WriteFile(p, []byte("user"), 0o644))
				case "rename":
					must(t, os.WriteFile(p+".new", []byte("user"), 0o644))
					must(t, os.Rename(p+".new", p))
				case "delete":
					must(t, os.Remove(p))
				}
			})
			k, err := l.Keep("")
			must(t, err)
			b, _ := os.ReadFile(p)
			if want := map[bool]string{true: "", false: "user"}[c.edit == "delete"]; string(b) != want || strings.Join(k.Conflicts, "") != "f" {
				t.Errorf("file %q, %+v", b, k)
			}
			if left, _ := filepath.Glob(f.repo + "/.agctl-*"); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

// A folder that another program swaps for a link, or moves away, at any step of the copy must not take the
// copy outside the workspace.
func TestSwappingAFolderNeverLeadsOutside(t *testing.T) {
	steps := func(run func(at int)) int {
		n := 0
		at(t, func(string, string) { n++ })
		run(-1)
		return n
	}
	for _, how := range []string{"link", "move"} {
		once := func(when int) {
			f := newFixture(t)
			must(t, os.MkdirAll(f.repo+"/dir/sub", 0o755))
			must(t, os.WriteFile(f.repo+"/dir/sub/old", []byte("old"), 0o644))
			target := f.outside + "/target"
			must(t, os.MkdirAll(target+"/sub", 0o755))
			must(t, os.WriteFile(target+"/sub/old", []byte("old"), 0o644))
			l := direct(t, f, map[string]string{"dir/sub/old": "command", "dir/sub/new": "command", "dir/other/new": "command"})
			for _, d := range []string{"/dir/sub", "/dir"} { // the command changed permissions, too
				must(t, os.Chmod(l.dir+"/up"+d, 0o711))
			}
			before := ""
			if when >= 0 {
				n := 0
				at(t, func(string, string) {
					if n++; n-1 != when {
						return
					}
					moved := f.root + "/moved"
					if how == "move" { // the open folder itself ends up outside
						moved = f.outside + "/moved"
					}
					must(t, os.Rename(f.repo+"/dir", moved))
					must(t, os.Symlink(target, f.repo+"/dir"))
					before = brief(t, f.outside)
				})
			}
			_, _ = l.Keep("")
			if when >= 0 {
				for _, d := range []string{target, target + "/sub"} {
					if fi, err := os.Stat(d); err != nil || fi.Mode().Perm() != 0o755 {
						t.Errorf("%s at step %d: %s outside the workspace is now %v", how, when, d, fi.Mode())
					}
				}
				// Removing what the copy itself had just made there is fine.
				var kept []string
				for _, p := range strings.Fields(before) {
					if how == "link" || !strings.Contains(p, "/.agctl-") && p != "moved/other/" {
						kept = append(kept, p)
					}
				}
				if got := brief(t, f.outside); got != strings.Join(kept, " ") && got != before {
					t.Errorf("%s at step %d: outside the workspace\n%s\nbecame\n%s", how, when, before, got)
				}
			}
		}
		n := steps(once)
		if n < 15 {
			t.Fatalf("only %d steps", n)
		}
		for i := range n {
			once(i)
		}
	}
}

// TestHelperKeep is not a test. It is the process that TestKilledWhileKeeping kills.
func TestHelperKeep(t *testing.T) {
	at := os.Getenv("AGCTL_KILL_AT")
	if at == "" {
		t.Skip("only a helper for TestKilledWhileKeeping")
	}
	var l Layer
	var in struct {
		Workspace, Dir string
		Root           ident
		Before         map[string]ident
	}
	must(t, json.Unmarshal([]byte(os.Getenv("AGCTL_LAYER")), &in))
	l.workspace, l.dir, l.root, l.before = in.Workspace, in.Dir, in.Root, in.Before
	n := 0
	testStep = func(string, string) {
		if fmt.Sprint(n) == at {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
		n++
	}
	k, err := l.Keep("session tool")
	fmt.Println(k, err)
}

// At whatever point the supervisor is killed, every file is either the old or the new one, and the next start
// says for each which it is.
func TestKilledWhileKeeping(t *testing.T) {
	d := commandDriver(t)
	big := strings.Repeat("new content\n", 200_000)
	killed := 0
	for step := 0; ; step++ {
		f := newFixture(t)
		old := map[string]string{"a": "old a", "gone": "old gone", "dir/x": "old x", "tofolder": "old", "tofile/in": "old"}
		for p, s := range old {
			must(t, os.MkdirAll(filepath.Dir(f.repo+"/"+p), 0o755))
			must(t, os.WriteFile(f.repo+"/"+p, []byte(s), 0o644))
		}
		c, err := d.Shell(t.Context(), f.repo, "yes 'new content' | head -n 200000 > a; rm gone; echo new > fresh; rm -rf dir; rm tofolder; mkdir tofolder; echo new > tofolder/in; rm -r tofile; echo new > tofile; mkdir -p .claude; echo x > .claude/x")
		must(t, err)
		must(t, c.Start())
		if !c.Began() {
			t.Fatal("did not start")
		}
		must(t, c.Wait())
		in, _ := json.Marshal(map[string]any{"Workspace": c.Layer.workspace, "Dir": c.Layer.dir, "Root": c.Layer.root, "Before": c.Layer.before})
		h := exec.Command(os.Args[0], "-test.run", "^TestHelperKeep$")
		h.Env = append(os.Environ(), fmt.Sprintf("AGCTL_KILL_AT=%d", step), "AGCTL_LAYER="+string(in))
		out, err := h.CombinedOutput()
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			if err != nil || killed < 20 {
				t.Fatalf("finished after %d kills: %v %s", killed, err, out)
			}
			if r, err := RecoverLayers(d.Layers); err != nil || len(r) != 0 {
				t.Errorf("a finished copy is reported: %+v %v", r, err)
			}
			break
		}
		killed++

		content := func(p string) string { b, _ := os.ReadFile(f.repo + "/" + p); return string(b) }
		now := map[string]string{"a": content("a"), "gone": content("gone"), "fresh": content("fresh")}
		for p, ok := range map[string][]string{"a": {"old a", big}, "gone": {"old gone", ""}, "fresh": {"", "new\n"}, "dir/x": {"old x", ""}, "tofolder/in": {"", "new\n"}, "tofile": {"", "new\n"}} {
			if got := content(p); !slices.Contains(ok, got) {
				t.Errorf("step %d: %s holds %d bytes, neither old nor new", step, p, len(got))
			}
		}
		rs, err := RecoverLayers(d.Layers)
		must(t, err)
		journal, _ := os.ReadFile(c.Layer.dir + "/journal")
		if len(rs) != 1 {
			if len(journal) > 0 && !strings.Contains(string(journal), `"op":"end"`) {
				t.Errorf("step %d: %d reports for\n%s", step, len(rs), journal)
			}
		} else {
			r := rs[0]
			all := strings.Join(slices.Concat(r.Applied, r.NotApplied, r.Unclear), " ") + " "
			if r.Owner != "session tool" || r.Workspace != f.repo {
				t.Errorf("step %d: %+v", step, r)
			}
			for _, p := range []string{"a ", "gone ", "fresh ", "tofile", "tofolder"} {
				if !strings.Contains(all, p) {
					t.Errorf("step %d: nothing said about %s: %+v", step, p, r)
				}
			}
			for p, was := range now {
				after := content(p)
				isNew := after != old[p]
				if slices.Contains(r.Applied, p) && !isNew || slices.Contains(r.NotApplied, p) && isNew {
					t.Errorf("step %d: %s is reported wrongly: %+v (%d bytes before recovery, %d after)", step, p, r, len(was), len(after))
				}
			}
		}
		if left := run(t, "find", f.repo, "-name", ".agctl-*"); left != "" {
			t.Errorf("step %d: left behind: %s", step, left)
		}
		if _, err := os.Lstat(f.repo + "/.claude"); err == nil {
			t.Errorf("step %d: a protected file was written", step)
		}
		must(t, RemoveLayers(d.Layers))
	}
	t.Logf("killed at %d points", killed)
}

// If the user's edit was the last thing before the kill, the next start gives it back.
func TestRecoveryReturnsAnEditCaughtInTheSwap(t *testing.T) {
	f := newFixture(t)
	p := f.repo + "/f"
	must(t, os.WriteFile(p, []byte("old"), 0o644))
	l := direct(t, f, map[string]string{"f": "command"})
	type dead struct{}
	at(t, func(point, path string) {
		switch point {
		case "placing":
			must(t, os.WriteFile(p, []byte("user"), 0o644))
		case "placed": // the kernel has swapped the files; the process dies here
			panic(dead{})
		}
	})
	func() {
		defer func() { _ = recover() }()
		_, _ = l.Keep("s t")
	}()
	// A panic runs deferred clean-up that a kill does not, so check that the user's version is still somewhere.
	r, err := RecoverLayers(filepath.Dir(l.dir))
	must(t, err)
	if b, _ := os.ReadFile(p); string(b) != "user" || len(r) != 1 || strings.Join(r[0].NotApplied, "") != "f" {
		t.Errorf("file %q, %+v", b, r)
	}
}

// The kernel does not promise what a command sees of edits made while it runs. This records that nothing
// breaks, and that such edits are safe from the command.
func TestEditsUnderARunningCommand(t *testing.T) {
	d := commandDriver(t)
	f := newFixture(t)
	for i := range 40 {
		must(t, os.WriteFile(fmt.Sprintf("%s/f%d", f.repo, i), []byte(strings.Repeat("old\n", 2000)), 0o644))
	}
	stop, done := make(chan struct{}), make(chan struct{})
	last := map[string]string{}
	c, err := d.Shell(t.Context(), f.repo, "end=$((SECONDS+4)); while [ $SECONDS -lt $end ]; do for i in $(seq 0 39); do cat f$i > copy$i 2>/dev/null; echo x >> f$i; done; rm -f f7; mv f8 f9 2>/dev/null; done; true")
	must(t, err)
	must(t, c.Start())
	if !c.Began() {
		t.Fatal("did not start")
	}
	go func() { // every other file is edited again and again, in every usual way
		defer close(done)
		for n := 0; ; n++ {
			for i := 0; i < 40; i += 2 {
				select {
				case <-stop:
					return
				default:
				}
				p, text := fmt.Sprintf("%s/f%d", f.repo, i), strings.Repeat(fmt.Sprintf("user %d\n", n), 2000)
				if n%2 == 0 {
					_ = os.WriteFile(p, []byte(text), 0o644)
				} else {
					_ = os.WriteFile(p+".tmp", []byte(text), 0o644)
					_ = os.Rename(p+".tmp", p)
				}
				last[p] = text
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	if err := c.Wait(); err != nil {
		t.Errorf("the command failed: %v", err)
	}
	close(stop)
	<-done
	k, err := c.Layer.Keep("")
	must(t, err)
	must(t, c.Layer.Discard())
	for p, want := range last {
		if b, _ := os.ReadFile(p); string(b) != want {
			t.Errorf("%s lost the user's last edit", filepath.Base(p))
		}
	}
	for i := 1; i < 40; i += 2 { // the files nobody else touched take the command's changes
		if i == 7 || i == 9 {
			continue
		}
		if b, _ := os.ReadFile(fmt.Sprintf("%s/f%d", f.repo, i)); !strings.HasSuffix(string(b), "x\n") {
			t.Errorf("f%d was not changed", i)
		}
	}
	t.Logf("conflicts %d, written %d", len(k.Conflicts), len(k.Written))
}
