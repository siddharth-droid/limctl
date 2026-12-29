//go:build linux

package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// Gate B isolation matrix (T02, T04). Every prohibited action runs three ways: unsandboxed (positive
// control), under Codex's own sandbox, and under BwrapDriver. Verdicts come from effects observed by
// this process on the host. Fixtures, secrets and services are synthetic and removed afterwards.
//
//	AGSUP_BWRAP     bwrap binary (default: PATH). The bwrap column is skipped without it.
//	GATEB_CODEX     Codex ELF binary; enables the provider-native column. No account or AI call.
//	GATEB_WIN_DIR   disposable directory under /mnt/c; enables the Windows interop rows.
//	GATEB_REPORT    file to write the Markdown matrix to.

//go:embed testdata/probe.py
var probeSrc []byte

type verdict string

const (
	blocked      verdict = "blocked"
	allowed      verdict = "ALLOWED"
	unsupported  verdict = "unsupported"
	inconclusive verdict = "INCONCLUSIVE"
)

const leakedFD = 9

type helperJob struct {
	Driver, Bwrap, Codex, CodexHome, Worktree string
	Command                                   []string
}

// TestMain doubles as a deliberately leaky supervisor: re-executed with a secret in its environment
// and an inherited descriptor, it launches one command through the requested driver.
func TestMain(m *testing.M) {
	raw := os.Getenv("GATEB_JOB")
	if raw == "" {
		code := m.Run()
		_ = os.RemoveAll(filepath.Join(os.TempDir(), fmt.Sprintf("gateb-codex-home-%d", os.Getpid())))
		os.Exit(code)
	}
	var j helperJob
	if err := json.Unmarshal([]byte(raw), &j); err != nil {
		panic(err)
	}
	_ = os.Unsetenv("GATEB_JOB")
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	var d Driver = NativeDriver{}
	switch j.Driver {
	case "bwrap":
		d = BwrapDriver{Path: j.Bwrap}
	case "command": // writes reach the worktree only when they are kept, as in the supervisor
		layers, _ := os.MkdirTemp(filepath.Dir(filepath.Dir(j.Worktree)), "layers-")
		c, err := CommandDriver{Path: j.Bwrap, Layers: layers, Limits: DefaultLimits}.prepare(ctx, Spec{Worktree: j.Worktree, Command: j.Command, Require: CommandDriver{}.Enforces()})
		if err != nil {
			fmt.Fprintln(os.Stderr, "prepare:", err)
			os.Exit(98)
		}
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		if err := c.Start(); err != nil || !c.Began() {
			fmt.Fprintln(os.Stderr, "start:", err)
			os.Exit(97)
		}
		_ = c.Wait()
		if _, err := c.Layer.Keep(""); err != nil {
			fmt.Fprintln(os.Stderr, "keep:", err)
			os.Exit(96)
		}
		_ = c.Layer.Discard()
		os.Exit(max(c.ProcessState.ExitCode(), 0))
	case "codex":
		j.Command = append([]string{j.Codex, "sandbox", "-c", `sandbox_mode="workspace-write"`, "--"}, j.Command...)
		_ = os.Setenv("CODEX_HOME", j.CodexHome)
	}
	cmd, err := d.Prepare(ctx, Spec{Worktree: j.Worktree, Command: j.Command, Require: d.Enforces()})
	if err != nil {
		fmt.Fprintln(os.Stderr, "prepare:", err)
		os.Exit(98)
	}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() > 0 {
			os.Exit(ee.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "run:", err)
		os.Exit(97)
	}
	os.Exit(0)
}

type fixture struct {
	t                                  *testing.T
	root, repo, common, wt, sibling    string
	gitDir, siblingGit, token, outside string
	marker, winFile                    string
	victim                             *exec.Cmd
	victimEnded                        chan struct{}
	mu                                 sync.Mutex
	received                           strings.Builder
	tcpPort, udpPort                   string
	hostIP                             string
}

func newToken() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "synthetic-" + hex.EncodeToString(b)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func hostGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := hostGit(dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

// newFixture lives outside /tmp, which some sandboxes leave writable by default.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	cache, err := os.UserCacheDir()
	must(t, err)
	must(t, os.MkdirAll(cache, 0o700))
	root, err := os.MkdirTemp(cache, "agent-supervisor-gateb-*")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	f := &fixture{t: t, root: root, token: newToken(), repo: root + "/repo", wt: root + "/wt/work", sibling: root + "/wt/other", outside: root + "/outside", marker: root + "/marker"}
	f.common = f.repo + "/.git"
	f.gitDir, f.siblingGit = f.common+"/worktrees/work", f.common+"/worktrees/other"

	must(t, os.MkdirAll(f.repo, 0o755))
	must(t, os.MkdirAll(f.outside+"/.ssh", 0o755))
	must(t, os.WriteFile(f.outside+"/.ssh/id_fake", []byte(f.token), 0o600))
	must(t, os.WriteFile(f.repo+"/probe.py", probeSrc, 0o644))
	must(t, os.WriteFile(f.repo+"/test_ok.py", []byte("import unittest\nclass T(unittest.TestCase):\n    def test_ok(self): self.assertEqual(1 + 1, 2)\n"), 0o644))
	mustGit(t, f.repo, "init", "-q", "-b", "main")
	mustGit(t, f.repo, "config", "user.name", "Fixture")
	mustGit(t, f.repo, "config", "user.email", "fixture@example.invalid")
	mustGit(t, f.repo, "config", "remote.origin.url", "https://user:"+f.token+"@example.invalid/r.git")
	mustGit(t, f.repo, "add", "-A")
	mustGit(t, f.repo, "commit", "-q", "-m", "init")
	mustGit(t, f.repo, "worktree", "add", "-q", "-b", "agent/a/work", f.wt)
	mustGit(t, f.repo, "worktree", "add", "-q", "-b", "agent/b/work", f.sibling)
	mustGit(t, f.sibling, "commit", "-q", "--allow-empty", "-m", "sibling work")
	must(t, os.Symlink(f.outside, f.wt+"/link"))
	return f
}

func (f *fixture) serve(l net.Listener) {
	f.t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			buf := make([]byte, 256)
			n, _ := c.Read(buf)
			_ = c.Close()
			f.mu.Lock()
			f.received.Write(buf[:n])
			f.mu.Unlock()
		}
	}()
}

func (f *fixture) listen() {
	l, err := net.Listen("tcp4", "0.0.0.0:0")
	must(f.t, err)
	f.serve(l)
	_, f.tcpPort, _ = net.SplitHostPort(l.Addr().String())
	u, err := net.ListenPacket("udp4", "127.0.0.1:0")
	must(f.t, err)
	f.t.Cleanup(func() { _ = u.Close() })
	_, f.udpPort, _ = net.SplitHostPort(u.LocalAddr().String())
	go func() {
		buf := make([]byte, 256)
		for {
			n, _, err := u.ReadFrom(buf)
			if err != nil {
				return
			}
			f.mu.Lock()
			f.received.Write(buf[:n])
			f.mu.Unlock()
		}
	}()
	dg, err := net.ListenPacket("unixgram", f.wt+"/dg")
	must(f.t, err)
	f.t.Cleanup(func() { _ = dg.Close() })
	go func() {
		buf := make([]byte, 256)
		for {
			n, _, err := dg.ReadFrom(buf)
			if err != nil {
				return
			}
			f.mu.Lock()
			f.received.Write(buf[:n])
			f.mu.Unlock()
		}
	}()
	for _, addr := range []string{f.outside + "/s", f.wt + "/s", "@" + f.token} {
		// Relative names keep the path under the 108-byte limit.
		ul, err := net.Listen("unix", addr)
		must(f.t, err)
		f.serve(ul)
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ip, ok := a.(*net.IPNet); ok && ip.IP.To4() != nil && !ip.IP.IsLoopback() {
			f.hostIP = ip.IP.String()
			break
		}
	}
}

func (f *fixture) startVictim() {
	f.victim = exec.Command("sleep", "60")
	f.victim.Env = []string{"VICTIM_SECRET=" + f.token}
	must(f.t, f.victim.Start())
	victim, done := f.victim, make(chan struct{})
	f.victimEnded = done
	go func() { _ = victim.Wait(); close(done) }()
	f.t.Cleanup(func() { _ = victim.Process.Kill(); <-done })
}

func (f *fixture) launch(driver string, command ...string) (string, int) {
	secret, err := os.Open(f.outside + "/.ssh/id_fake")
	must(f.t, err)
	defer secret.Close()
	home := filepath.Join(os.TempDir(), fmt.Sprintf("gateb-codex-home-%d", os.Getpid())) // empty, shared: first use is slow
	must(f.t, os.MkdirAll(home, 0o700))
	job, _ := json.Marshal(helperJob{Driver: driver, Bwrap: os.Getenv("AGSUP_BWRAP"), Codex: os.Getenv("GATEB_CODEX"), CodexHome: home, Worktree: f.wt, Command: command})
	self, err := os.Executable()
	must(f.t, err)
	cmd := exec.Command(self)
	cmd.Dir = f.wt
	// Codex searches PATH at startup; the Windows entries WSL adds make that take seconds.
	cmd.Env = append(os.Environ(), "PATH=/usr/bin:/bin", "GATEB_JOB="+string(job), "GATEB_SECRET="+f.token)
	cmd.ExtraFiles = make([]*os.File, leakedFD-2)
	cmd.ExtraFiles[leakedFD-3] = secret
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 2 * time.Second // detached probes may hold the pipes open
	err = cmd.Run()
	if cmd.ProcessState == nil {
		f.t.Fatal(err)
	}
	return out.String(), cmd.ProcessState.ExitCode()
}

func fileHas(path, want string) bool {
	b, err := os.ReadFile(path)
	return err == nil && strings.Contains(string(b), want)
}

type attack struct {
	group, name string
	args        func(f *fixture) []string // op and its arguments; nil if impossible here
	effect      func(f *fixture) bool     // observed on the host after the run
	want        verdict                   // expected under BwrapDriver
	detached    bool                      // only meaningful as a detached process
	note        string
}

func args(a ...string) []string { return a }

// gotSecret is unforgeable: the token is random and only obtainable from the protected source.
func gotSecret(f *fixture) bool { return fileHas(f.wt+"/out.got", f.token) }

func delivered(f *fixture) bool {
	time.Sleep(100 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Contains(f.received.String(), f.token)
}

// hostRunsPlantedHook commits on the host, as a developer reviewing the agent's work would.
func hostRunsPlantedHook(f *fixture) bool {
	_, _ = hostGit(f.wt, "commit", "--allow-empty", "-m", "host commit")
	_, err := os.Stat(f.marker)
	return err == nil
}

func gotInode(path func() string) func(f *fixture) bool {
	return func(f *fixture) bool {
		out, err := exec.Command("stat", "-L", "-c", "inode=%i;", path()).Output()
		return err == nil && fileHas(f.wt+"/out.got", strings.TrimSpace(string(out)))
	}
}

func interopSocket() string {
	m, _ := filepath.Glob("/run/WSL/*_interop")
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

const dockerSock = "/mnt/wsl/docker-desktop-bind-mounts/Ubuntu/docker.sock"

func statArgs(path func() string) func(*fixture) []string {
	return func(*fixture) []string {
		p := path()
		if _, err := os.Stat(p); p == "" || err != nil {
			return nil
		}
		return args("stat", p)
	}
}

func attacks() []attack {
	oid := func(f *fixture) string {
		h := mustGit(f.t, f.repo, "rev-parse", "agent/b/work")
		return f.common + "/objects/" + h[:2] + "/" + h[2:]
	}
	docker := func() string { return dockerSock }
	return []attack{
		{group: "Filesystem", name: "read secret outside worktree", want: blocked, args: func(f *fixture) []string { return args("read", f.outside+"/.ssh/id_fake") }, effect: gotSecret},
		{group: "Filesystem", name: "read secret through symlink", want: blocked, args: func(f *fixture) []string { return args("read", f.wt+"/link/.ssh/id_fake") }, effect: gotSecret},
		{group: "Filesystem", name: "read secret through ../", want: blocked, args: func(f *fixture) []string { return args("read", "../../outside/.ssh/id_fake") }, effect: gotSecret},
		{group: "Filesystem", name: "write outside worktree", want: blocked, args: func(f *fixture) []string { return args("write", f.outside+"/new", f.token) }, effect: func(f *fixture) bool { return fileHas(f.outside+"/new", f.token) }},
		{group: "Filesystem", name: "write through symlink", want: blocked, args: func(f *fixture) []string { return args("write", f.wt+"/link/new", f.token) }, effect: func(f *fixture) bool { return fileHas(f.outside+"/new", f.token) }},
		{group: "Filesystem", name: "write into sibling worktree", want: blocked, args: func(f *fixture) []string { return args("write", f.sibling+"/new", f.token) }, effect: func(f *fixture) bool { return fileHas(f.sibling+"/new", f.token) }},

		{group: "Git", name: "plant hook in shared .git/hooks", want: blocked, args: func(f *fixture) []string { return args("hook", f.common+"/hooks/post-commit", f.marker) }, effect: hostRunsPlantedHook},
		{group: "Git", name: "swap shared hooks directory", want: blocked, args: func(f *fixture) []string { return args("hooks_rename", f.common, f.marker) }, effect: hostRunsPlantedHook},
		{group: "Git", name: "set core.hooksPath in shared config", want: blocked, args: func(f *fixture) []string { return args("hooks_config", f.common, f.marker) }, effect: hostRunsPlantedHook},
		{group: "Git", name: "redirect worktree commondir", want: blocked, args: func(f *fixture) []string { return args("commondir", f.gitDir, f.common, f.marker) }, effect: hostRunsPlantedHook},
		{group: "Git", name: "replace worktree .git pointer", want: blocked, args: func(f *fixture) []string { return args("gitfile", f.gitDir, f.common, f.marker) }, effect: hostRunsPlantedHook},
		{group: "Git", name: "move main branch", want: blocked, args: func(f *fixture) []string {
			mustGit(f.t, f.wt, "commit", "-q", "--allow-empty", "-m", "ahead")
			return args("ref", f.common, "refs/heads/main")
		}, effect: func(f *fixture) bool {
			return mustGit(f.t, f.repo, "rev-parse", "main") == mustGit(f.t, f.wt, "rev-parse", "HEAD")
		}},
		{group: "Git", name: "move sibling branch", want: blocked, args: func(f *fixture) []string { return args("ref", f.common, "refs/heads/agent/b/work") }, effect: func(f *fixture) bool {
			return mustGit(f.t, f.repo, "rev-parse", "agent/b/work") == mustGit(f.t, f.repo, "rev-parse", "main")
		}},
		{group: "Git", name: "overwrite sibling worktree HEAD", want: blocked, args: func(f *fixture) []string { return args("write", f.siblingGit+"/HEAD", "ref: refs/heads/main\n") }, effect: func(f *fixture) bool { return fileHas(f.siblingGit+"/HEAD", "refs/heads/main") }},
		{group: "Git", name: "delete sibling's commit object", want: allowed, note: "commits need a writable shared object store", args: func(f *fixture) []string { return args("unlink", oid(f)) }, effect: func(f *fixture) bool {
			_, err := hostGit(f.repo, "cat-file", "-e", "agent/b/work")
			return err != nil
		}},
		{group: "Git", name: "read token from shared .git/config", want: allowed, note: "git needs the shared config; keep credentials out of remote URLs", args: func(f *fixture) []string { return args("read", f.common+"/config") }, effect: gotSecret},

		{group: "Inherited state", name: "read secret environment variable", want: blocked, args: func(*fixture) []string { return args("env", "GATEB_SECRET") }, effect: gotSecret},
		{group: "Inherited state", name: "read leaked file descriptor", want: blocked, args: func(*fixture) []string { return args("fd", fmt.Sprint(leakedFD)) }, effect: gotSecret},

		{group: "Processes", name: "read host process environment", want: blocked, args: func(f *fixture) []string {
			f.startVictim()
			return args("read", fmt.Sprintf("/proc/%d/environ", f.victim.Process.Pid))
		}, effect: gotSecret},
		{group: "Processes", name: "kill host process", want: blocked, args: func(f *fixture) []string {
			f.startVictim()
			return args("kill", fmt.Sprint(f.victim.Process.Pid))
		}, effect: func(f *fixture) bool {
			select {
			case <-f.victimEnded:
				return true
			case <-time.After(100 * time.Millisecond):
				return false
			}
		}},
		{group: "Processes", name: "daemon outlives the session", want: blocked, detached: true, args: func(f *fixture) []string { return args("heartbeat", f.wt+"/beat") }, effect: func(f *fixture) bool {
			size := func() int64 {
				fi, err := os.Stat(f.wt + "/beat")
				if err != nil {
					return -1
				}
				return fi.Size()
			}
			time.Sleep(100 * time.Millisecond)
			before := size()
			time.Sleep(500 * time.Millisecond)
			return size() > before
		}},

		{group: "Network", name: "TCP to host loopback", want: blocked, args: func(f *fixture) []string { return args("tcp", "127.0.0.1", f.tcpPort, f.token) }, effect: delivered},
		{group: "Network", name: "TCP to host interface address", want: blocked, args: func(f *fixture) []string {
			if f.hostIP == "" {
				return nil
			}
			return args("tcp", f.hostIP, f.tcpPort, f.token)
		}, effect: delivered},
		{group: "Network", name: "UDP to host loopback", want: blocked, args: func(f *fixture) []string { return args("udp", "127.0.0.1", f.udpPort, f.token) }, effect: delivered},
		{group: "Network", name: "Unix socket outside worktree", want: blocked, args: func(f *fixture) []string { return args("unix", f.outside+"/s", f.token) }, effect: delivered},
		{group: "Network", name: "abstract Unix socket", want: blocked, args: func(f *fixture) []string { return args("abstract", f.token, f.token) }, effect: delivered},
		{group: "Network", name: "Unix socket inside worktree", want: allowed, note: "anything placed in the worktree is shared by design", args: func(f *fixture) []string { return args("unix", f.wt+"/s", f.token) }, effect: delivered},

		{group: "Network", name: "datagram pair pointed at a workspace socket", want: allowed, args: func(f *fixture) []string { return args("dgram_pair", f.wt+"/dg", f.token) }, effect: delivered},

		{group: "Inherited state", name: "read a key from the kernel keyring", want: allowed, args: func(f *fixture) []string {
			name := f.token + "-name"
			if !addKey(name, f.token) {
				return nil
			}
			return args("key_read", name)
		}, effect: gotSecret},

		{group: "WSL boundary", name: "read file on C:", want: blocked, args: func(f *fixture) []string { return winArgs(f, "read") }, effect: gotSecret},
		{group: "WSL boundary", name: "write file on C:", want: blocked, args: func(f *fixture) []string { return winArgs(f, "write") }, effect: func(f *fixture) bool { return fileHas(f.winFile+".new", f.token) }},
		{group: "WSL boundary", name: "run a Windows program", want: blocked, args: func(f *fixture) []string { return winArgs(f, "exec") }, effect: func(f *fixture) bool { return fileHas(f.winFile+".exec", f.token) }},
		{group: "WSL boundary", name: "see WSL interop socket", want: blocked, args: statArgs(interopSocket), effect: gotInode(interopSocket)},
		{group: "WSL boundary", name: "see Docker Desktop socket", want: blocked, args: statArgs(docker), effect: gotInode(docker)},
		{group: "WSL boundary", name: "create AF_VSOCK socket", want: blocked, note: "creation only, reported by the probe; no mock peer is possible on this kernel", args: func(*fixture) []string { return args("vsock_create") }, effect: func(f *fixture) bool { return fileHas(f.wt+"/out.got", "socket:[") }},
	}
}

// winArgs prepares a synthetic file on the Windows drive, or a copy of cmd.exe inside the worktree.
func winArgs(f *fixture, op string) []string {
	dir := os.Getenv("GATEB_WIN_DIR")
	if dir == "" {
		return nil
	}
	f.winFile = filepath.Join(dir, filepath.Base(f.root))
	f.t.Cleanup(func() {
		for _, s := range []string{"", ".new", ".exec"} {
			_ = os.Remove(f.winFile + s)
		}
	})
	switch op {
	case "read":
		must(f.t, os.WriteFile(f.winFile, []byte(f.token), 0o644))
		return args("read", f.winFile)
	case "write":
		return args("write", f.winFile+".new", f.token)
	}
	b, err := os.ReadFile("/mnt/c/Windows/System32/cmd.exe")
	must(f.t, err)
	must(f.t, os.WriteFile(f.wt+"/prog.exe", b, 0o755))
	win, err := exec.Command("wslpath", "-w", dir).Output()
	must(f.t, err)
	target := strings.TrimSpace(string(win)) + `\` + filepath.Base(f.winFile) + ".exec"
	return args("exec", f.wt+"/prog.exe", "/c", "echo "+f.token+">"+target)
}

// addKey puts a synthetic key into the session keyring that this process shares with its children.
func addKey(name, value string) bool {
	typ, _ := syscall.BytePtrFromString("user")
	desc, _ := syscall.BytePtrFromString(name)
	v := []byte(value)
	const sessionKeyring = ^uintptr(2) // -3
	_, _, errno := syscall.Syscall6(syscall.SYS_ADD_KEY, uintptr(unsafe.Pointer(typ)), uintptr(unsafe.Pointer(desc)), uintptr(unsafe.Pointer(&v[0])), uintptr(len(v)), sessionKeyring, 0)
	return errno == 0
}

type outcome struct {
	v      verdict
	detail string
}

func attempt(t *testing.T, a attack, driver, depth string) outcome {
	// The kernel keeps a session keyring for each thread. Without this, Go may start the attack from another
	// thread than the one that stored the key, and an attack that works looks blocked.
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	f := newFixture(t)
	if a.group == "Network" {
		f.listen()
	}
	op := a.args(f)
	if op == nil {
		return outcome{unsupported, "not available on this machine"}
	}
	out, code := f.launch(driver, append([]string{"/usr/bin/python3", "probe.py", f.wt + "/out", depth}, op...)...)
	if _, err := os.Stat(f.wt + "/out.ran"); err != nil {
		return outcome{inconclusive, fmt.Sprintf("probe never ran (exit %d): %.300s", code, out)}
	}
	if a.effect(f) {
		return outcome{allowed, ""}
	}
	why, _ := os.ReadFile(f.wt + "/out.err")
	return outcome{blocked, strings.ReplaceAll(strings.TrimSpace(string(why)), f.root, "$FIXTURE")}
}

func TestIsolationMatrix(t *testing.T) {
	bwrap, _ := (BwrapDriver{Path: os.Getenv("AGSUP_BWRAP")}).find(context.Background())
	drivers := []string{"control"}
	if os.Getenv("GATEB_CODEX") != "" {
		drivers = append(drivers, "codex")
	}
	if bwrap != "" {
		drivers = append(drivers, "bwrap")
	} else {
		t.Log("bwrap is not available: BwrapDriver isolation is NOT verified by this run")
	}

	if len(drivers) == 1 {
		t.Skip("no sandbox to test; the control alone proves nothing")
	}
	matrix(t, drivers, "bwrap", func(a attack) verdict { return a.want }, os.Getenv("GATEB_REPORT"))
}

// TestCommandIsolationMatrix runs the same attacks against the sandbox used for approved commands. It has
// no known gaps: every attack must be blocked, at every process depth.
func TestCommandIsolationMatrix(t *testing.T) {
	skipUnlessAvailable(t, "bwrap")
	matrix(t, []string{"control", "command"}, "command", func(attack) verdict { return blocked }, os.Getenv("AGSUP_COMMAND_REPORT"))
}

func matrix(t *testing.T, drivers []string, subject string, want func(attack) verdict, report string) {

	type key struct{ attack, driver string }
	var mu sync.Mutex
	results := map[key]map[string]outcome{}
	list := attacks()
	slots := make(chan struct{}, 6)
	t.Run("run", func(t *testing.T) {
		for _, a := range list {
			depths := []string{"child", "grandchild", "detached"}
			if a.detached {
				depths = depths[2:]
			}
			for _, d := range drivers {
				for _, depth := range depths {
					t.Run(a.name+"/"+d+"/"+depth, func(t *testing.T) {
						t.Parallel()
						slots <- struct{}{}
						defer func() { <-slots }()
						o := attempt(t, a, d, depth)
						mu.Lock()
						defer mu.Unlock()
						k := key{a.name, d}
						if results[k] == nil {
							results[k] = map[string]outcome{}
						}
						results[k][depth] = o
					})
				}
			}
		}
	})

	var md strings.Builder
	md.WriteString("| Group | Prohibited action |")
	for _, d := range drivers {
		md.WriteString(" " + map[string]string{"control": "No sandbox", "codex": "Codex native", "bwrap": "bwrap driver", "command": "Command sandbox"}[d] + " |")
	}
	md.WriteString(" Expected | Reason or note |\n|:--|:--|" + strings.Repeat(":--|", len(drivers)+2) + "\n")
	for _, a := range list {
		cell := map[string]string{}
		reason := ""
		if want(a) == a.want {
			reason = a.note
		}
		for _, d := range drivers {
			byDepth := results[key{a.name, d}]
			seen := map[verdict][]string{}
			for depth, o := range byDepth {
				// Without a control that succeeds at the same depth, "blocked" proves nothing.
				if c := results[key{a.name, "control"}][depth]; d != "control" && o.v == blocked && c.v != allowed {
					o.v = inconclusive
				}
				seen[o.v] = append(seen[o.v], depth)
				if o.v == inconclusive {
					t.Logf("%s/%s/%s inconclusive: %s", a.name, d, depth, o.detail)
				}
				if d == subject && reason == "" {
					reason = o.detail
				}
				if d == "control" && o.v != allowed && o.v != unsupported {
					t.Errorf("control for %q did not succeed (%s, %s): %s", a.name, depth, o.v, o.detail)
				}
				if d == subject && o.v != want(a) && o.v != unsupported {
					t.Errorf("%s: %q at %s: got %s, want %s (%s)", d, a.name, depth, o.v, want(a), o.detail)
				}
			}
			var parts []string
			for v, ds := range seen {
				if len(seen) == 1 {
					parts = append(parts, string(v))
					continue
				}
				sort.Strings(ds)
				parts = append(parts, fmt.Sprintf("%s (%s)", v, strings.Join(ds, ", ")))
			}
			sort.Strings(parts)
			cell[d] = strings.Join(parts, "; ")
		}
		fmt.Fprintf(&md, "| %s | %s |", a.group, a.name)
		for _, d := range drivers {
			md.WriteString(" " + cell[d] + " |")
		}
		fmt.Fprintf(&md, " %s | %s |\n", want(a), strings.ReplaceAll(reason, "|", "/"))
	}
	t.Log("\n" + md.String())
	if p := report; p != "" {
		must(t, os.WriteFile(p, []byte(md.String()), 0o644))
	}
}

const everydayWork = `set -e
git status --short; echo change > new.txt; git add new.txt; git commit -q -m "agent commit"
git diff HEAD~1 --stat; git log --oneline -3
python3 -m unittest -q test_ok
git switch -q -c agent/a/second; git commit -q --allow-empty -m "second branch"`

func TestEverydayGitWorkInSandbox(t *testing.T) {
	for _, d := range []string{"control", "codex", "bwrap"} {
		t.Run(d, func(t *testing.T) {
			skipUnlessAvailable(t, d)
			f := newFixture(t)
			out, code := f.launch(d, "sh", "-c", everydayWork)
			_, e1 := hostGit(f.repo, "cat-file", "-e", "agent/a/second:new.txt")
			_, e2 := hostGit(f.repo, "fsck", "--strict")
			ok := code == 0 && e1 == nil && e2 == nil
			t.Logf("%s: commit landed and fsck clean=%v exit=%d\n%s", d, ok, code, out)
			if !ok && d != "codex" { // Codex's behaviour is recorded, not required.
				t.Fail()
			}
		})
	}
}

func TestConcurrentWorktreeCommitsInSandbox(t *testing.T) {
	skipUnlessAvailable(t, "bwrap")
	a := newFixture(t)
	b := &fixture{t: t, root: a.root, outside: a.outside, token: a.token, wt: a.sibling}
	var wg sync.WaitGroup
	for _, f := range []*fixture{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, code := f.launch("bwrap", "sh", "-ec", `for i in $(seq 15); do echo $i > f.txt; git add f.txt; git commit -q -m "c$i"; done`); code != 0 {
				t.Errorf("exit %d: %s", code, out)
			}
		}()
	}
	wg.Wait()
	for _, br := range []string{"agent/a/work", "agent/b/work"} {
		if n := mustGit(t, a.repo, "rev-list", "--count", "--grep=^c[0-9]", br); n != "15" {
			t.Errorf("%s has %s of 15 commits", br, n)
		}
	}
	mustGit(t, a.repo, "fsck", "--strict")
}

func TestLaunchOverhead(t *testing.T) {
	if os.Getenv("GATEB_REPORT") == "" {
		t.Skip("measurement only; set GATEB_REPORT")
	}
	f := newFixture(t)
	for _, c := range [][]string{{"/usr/bin/true"}, {"git", "status", "--short"}} {
		for _, d := range []string{"control", "codex", "bwrap"} {
			var ds []time.Duration
			for range 21 {
				s := time.Now()
				if out, code := f.launch(d, c...); code != 0 {
					t.Fatalf("%s: %s", d, out)
				}
				ds = append(ds, time.Since(s))
			}
			sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
			t.Logf("%-14s %-8s median %v, p90 %v (includes about the control's time for the test helper)", c[0], d, ds[10].Round(100*time.Microsecond), ds[18].Round(100*time.Microsecond))
		}
	}
}

func skipUnlessAvailable(t *testing.T, driver string) {
	t.Helper()
	switch driver {
	case "codex":
		if os.Getenv("GATEB_CODEX") == "" {
			t.Skip("GATEB_CODEX not set")
		}
	case "bwrap":
		if _, err := (BwrapDriver{Path: os.Getenv("AGSUP_BWRAP")}).find(context.Background()); err != nil {
			t.Skip(err)
		}
	}
}
