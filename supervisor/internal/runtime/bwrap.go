package runtime

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"syscall"
)

// BwrapDriver (Driver 1) runs commands in Linux namespaces using the distribution's bubblewrap. It
// mounts an allowlist: anything not listed in args does not exist inside.
//
// It provides no network at all, so it cannot yet host an agent that must reach its provider's API.
type BwrapDriver struct {
	Path string // bwrap binary; looked up in PATH when empty
}

func (BwrapDriver) ID() string { return "linux-bwrap" }

// HostsLiveAgents is false: the sandbox has no network.
func (BwrapDriver) HostsLiveAgents() bool { return false }

func (BwrapDriver) Enforces() []Guarantee {
	return []Guarantee{WriteConfined, ReadConfined, GitHostExecSafe, SiblingRefsSafe, NetworkNone, EnvScrubbed, ProcessContained, WSLInteropHidden}
}

func (d BwrapDriver) Prepare(ctx context.Context, spec Spec) (*exec.Cmd, error) {
	if err := checkRequired(d, spec); err != nil {
		return nil, err
	}
	if goruntime.GOOS != "linux" || goruntime.GOARCH != "amd64" {
		return nil, fmt.Errorf("%w: the seccomp filter is written for linux/amd64", ErrUnavailable)
	}
	bin, err := d.find(ctx)
	if err != nil {
		return nil, err
	}
	wt, err := inspectWorktree(ctx, spec.Worktree)
	if err != nil {
		return nil, err
	}

	filter, err := seccompFile()
	if err != nil {
		return nil, err
	}
	args := []string{
		"--unshare-all", "--unshare-user", "--disable-userns", "--die-with-parent", "--new-session",
		"--clearenv", "--seccomp", "3",
		"--ro-bind", "/usr", "/usr",
		"--symlink", "usr/bin", "/bin", "--symlink", "usr/sbin", "/sbin",
		"--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--ro-bind-try", "/etc/ld.so.cache", "/etc/ld.so.cache",
		"--ro-bind-try", "/etc/alternatives", "/etc/alternatives",
		"--ro-bind-try", "/etc/ssl/certs", "/etc/ssl/certs",
		"--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--dir", "/tmp/home",
	}
	args = append(args, wt.mounts()...)
	args = append(args, "--chdir", wt.path)
	env := map[string]string{
		"PATH": "/usr/bin:/bin", "HOME": "/tmp/home", "LANG": "C.UTF-8",
		"GIT_AUTHOR_NAME": wt.userName, "GIT_AUTHOR_EMAIL": wt.userEmail,
		"GIT_COMMITTER_NAME": wt.userName, "GIT_COMMITTER_EMAIL": wt.userEmail,
		// Automatic gc rewrites packed-refs, which is read-only here.
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "gc.auto", "GIT_CONFIG_VALUE_0": "0",
	}
	for k, v := range spec.Env {
		env[k] = v
	}
	for k, v := range env {
		if v != "" {
			args = append(args, "--setenv", k, v)
		}
	}
	args = append(args, "--")
	args = append(args, spec.Command...)

	if err := closeInheritedFDsOnExec(); err != nil {
		_ = filter.Close()
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = []string{} // bwrap itself needs nothing; keeps host variables out of its /proc entry
	cmd.ExtraFiles = []*os.File{filter}
	return cmd, nil
}

func (d BwrapDriver) find(ctx context.Context) (string, error) {
	bin := d.Path
	if bin == "" {
		p, err := exec.LookPath("bwrap")
		if err != nil {
			return "", fmt.Errorf("%w: bwrap not found (install the Ubuntu package bubblewrap)", ErrUnavailable)
		}
		bin = p
	}
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("%w: %s --version: %v", ErrUnavailable, bin, err)
	}
	f := strings.Split(strings.TrimPrefix(strings.TrimSpace(string(out)), "bubblewrap "), ".")
	if len(f) < 2 {
		return "", fmt.Errorf("%w: unrecognised bwrap version %q", ErrUnavailable, out)
	}
	major, err1 := strconv.Atoi(f[0])
	minor, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil || (major == 0 && minor < 8) {
		return "", fmt.Errorf("%w: bwrap 0.8 or newer required, got %q", ErrUnavailable, out)
	}
	return bin, nil
}

// worktree is a linked git worktree on a branch in a directory of its own, e.g. agent/<task>/work.
type worktree struct {
	path, gitDir, commonDir string
	refNamespace            string // e.g. refs/heads/agent/task-1
	userName, userEmail     string
}

func inspectWorktree(ctx context.Context, dir string) (worktree, error) {
	unsupported := func(format string, a ...any) (worktree, error) {
		return worktree{}, fmt.Errorf("%w: "+format, append([]any{ErrUnsupported}, a...)...)
	}
	git := func(args ...string) string {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	path, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return worktree{}, err
	}
	w := worktree{path: path, userName: git("config", "user.name"), userEmail: git("config", "user.email")}
	dirs := strings.Split(git("rev-parse", "--path-format=absolute", "--show-toplevel", "--git-dir", "--git-common-dir"), "\n")
	if len(dirs) != 3 || dirs[0] != path {
		return unsupported("%s is not the root of a git worktree", dir)
	}
	w.gitDir, w.commonDir = dirs[1], dirs[2]
	if filepath.Dir(w.gitDir) != filepath.Join(w.commonDir, "worktrees") {
		return unsupported("a linked worktree is required; the main checkout's .git cannot be protected separately")
	}
	if rel, err := filepath.Rel(path, w.commonDir); err != nil || !strings.HasPrefix(rel, "..") {
		return unsupported("the repository's .git is inside the worktree")
	}
	if git("config", "--type=bool", "extensions.worktreeConfig") == "true" {
		return unsupported("extensions.worktreeConfig lets a worktree set its own hooks path")
	}
	if s := git("config", "extensions.refStorage"); s != "" && s != "files" {
		return unsupported("ref storage %q", s)
	}
	if hp := git("rev-parse", "--path-format=absolute", "--git-path", "hooks"); !strings.HasPrefix(hp, w.commonDir+"/") {
		if rel, err := filepath.Rel(path, hp); err != nil || !strings.HasPrefix(rel, "..") {
			return unsupported("core.hooksPath is inside the worktree, so the agent could edit hooks the host runs")
		}
	}
	branch := git("symbolic-ref", "HEAD")
	w.refNamespace = filepath.Dir(branch)
	if !strings.HasPrefix(w.refNamespace, "refs/heads/") {
		return unsupported("branch %q needs its own directory, such as agent/<task>/work", branch)
	}
	for _, ref := range strings.Fields(git("for-each-ref", "--format=%(refname)", w.refNamespace)) {
		if ref != branch {
			return unsupported("%s also holds %s, which the agent could modify", w.refNamespace, ref)
		}
	}
	for _, d := range []string{w.refNamespace, "logs/" + w.refNamespace} {
		if err := os.MkdirAll(filepath.Join(w.commonDir, d), 0o755); err != nil {
			return worktree{}, err
		}
	}
	return w, nil
}

// mounts exposes the worktree read-write and the shared .git read-only, then opens only what a commit
// needs. Later mounts win. Mount points cannot be renamed or unlinked from inside.
func (w worktree) mounts() []string {
	ro := func(p string) []string { return []string{"--ro-bind", p, p} }
	rw := func(p string) []string { return []string{"--bind", p, p} }
	var a []string
	a = append(a, rw(w.path)...)
	a = append(a, ro(w.commonDir)...)
	a = append(a, rw(filepath.Join(w.commonDir, "objects"))...)
	a = append(a, rw(filepath.Join(w.commonDir, w.refNamespace))...)
	a = append(a, rw(filepath.Join(w.commonDir, "logs", w.refNamespace))...)
	a = append(a, rw(w.gitDir)...)
	// Redirecting any of these would make the host's git load config and hooks of the agent's choosing.
	a = append(a, ro(filepath.Join(w.gitDir, "commondir"))...)
	a = append(a, ro(filepath.Join(w.gitDir, "gitdir"))...)
	a = append(a, ro(filepath.Join(w.path, ".git"))...)
	return a
}

// closeInheritedFDsOnExec stops descriptors this process itself inherited from reaching the sandbox.
// bwrap passes on whatever it receives. Descriptors opened by Go are already close-on-exec.
func closeInheritedFDsOnExec() error {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return fmt.Errorf("list open descriptors: %w", err)
	}
	for _, e := range entries {
		if fd, err := strconv.Atoi(e.Name()); err == nil && fd > 2 {
			syscall.CloseOnExec(fd)
		}
	}
	return nil
}

// seccompFile returns a filter that refuses AF_VSOCK sockets, which network namespaces do not isolate
// and which reach the Windows host under WSL2. io_uring is refused because it can create sockets
// without the socket syscall.
func seccompFile() (*os.File, error) {
	return assemble([]rule{
		{call: sysIOURingSetup, errno: syscall.ENOSYS},
		{call: sysSocket, arg: 0, equals: []uint32{afVSock}, errno: syscall.EPERM},
	})
}

// commandFilter also refuses named Unix sockets. A socket file in the workspace may lead to any program on
// the host, and a filter cannot see paths, so the whole family is refused. Connected stream pairs, which
// Node.js and others use to talk to their own children, stay allowed. Datagram pairs do not: they can be
// connected again, to a name. The kernel keyring is refused because it is not separated by namespaces.
func commandFilter() (*os.File, error) {
	return assemble([]rule{
		{call: sysIOURingSetup, errno: syscall.ENOSYS},
		{call: sysAddKey, errno: syscall.ENOSYS}, {call: sysRequestKey, errno: syscall.ENOSYS}, {call: sysKeyctl, errno: syscall.ENOSYS},
		{call: sysSocket, arg: 0, equals: []uint32{syscall.AF_UNIX, afVSock}, errno: syscall.EPERM},
		{call: sysSocketpair, arg: 1, mask: 0xf, except: []uint32{syscall.SOCK_STREAM, syscall.SOCK_SEQPACKET}, errno: syscall.EPERM},
	})
}

const (
	sysSocket, sysSocketpair            = 41, 53
	sysAddKey, sysRequestKey, sysKeyctl = 248, 249, 250
	sysIOURingSetup                     = 425
	afVSock                             = 40
)

// rule refuses a system call: always, or when the low 32 bits of one argument (after mask) are in equals,
// or are not in except. The kernel reads the same 32 bits for these int arguments.
type rule struct {
	call           uint32
	arg            int
	mask           uint32
	equals, except []uint32
	errno          syscall.Errno
}

// assemble turns rules into a classic BPF program and returns a pipe that holds it. Calls of other
// architectures and of the x32 interface are refused, because their numbers mean something else.
func assemble(rules []rule) (*os.File, error) {
	const (
		ld, and, jeq, jge, ret = 0x20, 0x54, 0x15, 0x35, 0x06
		archX8664              = 0xC000003E
		allow, fail            = 0x7fff0000, 0x00050000
	)
	type ins struct {
		Code   uint16
		JT, JF uint8
		K      uint32
	}
	refuse := func(e syscall.Errno) ins { return ins{ret, 0, 0, fail | uint32(e)} }
	prog := []ins{
		{ld, 0, 0, 4}, {jeq, 1, 0, archX8664}, refuse(syscall.EPERM),
		{ld, 0, 0, 0}, {jge, 0, 1, 0x40000000}, refuse(syscall.ENOSYS),
	}
	for _, r := range rules {
		body := []ins{}
		if len(r.equals)+len(r.except) > 0 {
			body = append(body, ins{ld, 0, 0, uint32(16 + 8*r.arg)})
			if r.mask != 0 {
				body = append(body, ins{and, 0, 0, r.mask})
			}
			list, listed, other := r.equals, refuse(r.errno), ins{ret, 0, 0, allow}
			if len(r.except) > 0 {
				list, listed, other = r.except, other, listed
			}
			for i, v := range list { // a match jumps over the remaining comparisons and the default
				body = append(body, ins{jeq, uint8(len(list) - i), 0, v})
			}
			body = append(body, other, listed)
		} else {
			body = append(body, refuse(r.errno))
		}
		prog = append(prog, ins{jeq, 0, uint8(len(body)), r.call})
		prog = append(prog, body...)
	}
	prog = append(prog, ins{ret, 0, 0, allow})
	var buf bytes.Buffer
	if err := binary.Write(&buf, binary.LittleEndian, prog); err != nil {
		return nil, err
	}
	return pipeWith(buf.Bytes())
}
