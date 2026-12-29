package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"syscall"

	"agent-supervisor/internal/hostgit"
)

// Additional guarantees of CommandDriver.
const (
	GitReadOnly      Guarantee = "git_read_only"          // history and index can be read; nothing in .git can change
	GitConfigHidden  Guarantee = "git_config_hidden"      // remotes, credentials, hooks and reflogs do not exist inside
	NamedSocketsNone Guarantee = "no_named_sockets"       // cannot reach any Unix socket by name, not even one in the workspace
	KeyringHidden    Guarantee = "kernel_keyring_blocked" // the user's kernel keys cannot be read
)

// CommandDriver runs one approved command in one workspace, with no network. It is made for commands, not
// for agents. Everything visible inside is listed in Prepare; anything else does not exist there.
//
// It limits what a command can reach. It does not judge the command: inside the workspace the command may
// read, change or delete anything except .git.
type CommandDriver struct {
	Path       string   // bwrap binary; looked up in PATH when empty
	Toolchains []string // extra directories to show read-only, each added to PATH
	Protected  []string // directories no workspace or toolchain may contain or equal, such as the user's home
	Private    []string // directories no workspace or toolchain may touch at all, such as the supervisor's run directory
	Layers     string   // private directory where commands write before their changes are kept
	Limits     Limits   // the zero value sets none
}

// CommandDriverID identifies CommandDriver in records and on approval cards.
const CommandDriverID = "linux-bwrap-offline"

func (CommandDriver) ID() string            { return CommandDriverID }
func (CommandDriver) HostsLiveAgents() bool { return false }

func (CommandDriver) Enforces() []Guarantee {
	return []Guarantee{WriteConfined, ReadConfined, GitHostExecSafe, SiblingRefsSafe, NetworkNone, EnvScrubbed, ProcessContained, WSLInteropHidden,
		GitReadOnly, GitConfigHidden, NamedSocketsNone, KeyringHidden}
}

// Command is a prepared sandboxed command.
type Command struct {
	*exec.Cmd
	files []*os.File // the sandbox's ends; closed once it runs
	ready *os.File   // our end of the pipe on which the sandbox says it is complete

	// Layer holds what the command wrote. The caller must Keep or Discard it.
	Layer *Layer
}

const readyMark = "ready"

// Start starts the sandbox.
func (c *Command) Start() error {
	err := c.Cmd.Start()
	for _, f := range c.files {
		_ = f.Close()
	}
	if err != nil {
		_ = c.ready.Close()
	}
	return err
}

// Began waits until the sandbox is complete and the command is about to begin, and reports true. False
// means the sandbox could not be built, so the command did not run at all.
func (c *Command) Began() bool {
	defer c.ready.Close()
	buf := make([]byte, len(readyMark)+1)
	n := 0
	for n < len(buf) {
		m, err := c.ready.Read(buf[n:])
		n += m
		if err != nil {
			break
		}
	}
	return string(buf[:n]) == readyMark
}

// Shell prepares a shell command. No shell outside the sandbox sees the text.
func (d CommandDriver) Shell(ctx context.Context, workspace, command string) (*Command, error) {
	return d.prepare(ctx, Spec{Worktree: workspace, Command: []string{"/usr/bin/bash", "--noprofile", "--norc", "-c", command}, Require: d.Enforces()})
}

// Prepare implements Driver. Callers that need to know whether the sandbox started use Shell.
func (d CommandDriver) Prepare(ctx context.Context, spec Spec) (*exec.Cmd, error) {
	c, err := d.prepare(ctx, spec)
	if err != nil {
		return nil, err
	}
	return c.Cmd, nil
}

const tmpBytes = 1 << 30

func (d CommandDriver) prepare(ctx context.Context, spec Spec) (_ *Command, err error) {
	if err := checkRequired(d, spec); err != nil {
		return nil, err
	}
	if goruntime.GOOS != "linux" || goruntime.GOARCH != "amd64" {
		return nil, fmt.Errorf("%w: the seccomp filter is written for linux/amd64", ErrUnavailable)
	}
	bin, err := BwrapDriver{Path: d.Path}.find(ctx)
	if err != nil {
		return nil, err
	}
	ws, err := d.CheckWorkspace(spec.Worktree)
	if err != nil {
		return nil, err
	}
	tools, err := d.toolchains()
	if err != nil {
		return nil, err
	}

	c := &Command{}
	defer func() {
		if err != nil {
			if c.Layer != nil {
				_ = c.Layer.Discard()
			}
			for _, f := range append(c.files, c.ready) {
				if f != nil {
					_ = f.Close()
				}
			}
		}
	}()
	pass := func(f *os.File) string { // the descriptor number inside
		c.files = append(c.files, f)
		return fmt.Sprint(2 + len(c.files))
	}
	data := func(text string) (string, error) {
		f, err := pipeWith([]byte(text))
		if err != nil {
			return "", err
		}
		return pass(f), nil
	}
	filter, err := commandFilter()
	if err != nil {
		return nil, err
	}
	seccomp := pass(filter)
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	c.ready = r
	ready := pass(w)
	passwd, err := data(fmt.Sprintf("root:x:0:0::/nonexistent:/bin/false\ndev:x:%d:%d::/tmp/home:/bin/bash\n", os.Getuid(), os.Getgid()))
	if err != nil {
		return nil, err
	}
	group, err := data(fmt.Sprintf("dev:x:%d:\n", os.Getgid()))
	if err != nil {
		return nil, err
	}

	args := []string{
		"--unshare-all", "--unshare-user", "--disable-userns", "--die-with-parent", "--new-session", "--hostname", "sandbox",
		"--uid", fmt.Sprint(os.Getuid()), "--gid", fmt.Sprint(os.Getgid()), "--clearenv", "--seccomp", seccomp,
		"--ro-bind", "/usr", "/usr",
		"--symlink", "usr/bin", "/bin", "--symlink", "usr/sbin", "/sbin",
		"--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--ro-bind-try", "/etc/ld.so.cache", "/etc/ld.so.cache",
		"--ro-bind-try", "/etc/alternatives", "/etc/alternatives",
		"--ro-bind-data", passwd, "/etc/passwd", "--ro-bind-data", group, "/etc/group",
		"--proc", "/proc", "--dev", "/dev", "--size", fmt.Sprint(tmpBytes), "--tmpfs", "/tmp", "--dir", "/tmp/home",
	}
	path := []string{}
	for _, t := range tools {
		args = append(args, "--ro-bind", t, t)
		if fi, err := os.Stat(filepath.Join(t, "bin")); err == nil && fi.IsDir() {
			t = filepath.Join(t, "bin")
		}
		path = append(path, t)
	}
	if fi, err := os.Stat("/usr/local/go/bin"); err == nil && fi.IsDir() {
		path = append(path, "/usr/local/go/bin")
	}
	if d.Layers == "" {
		return nil, fmt.Errorf("%w: no directory for the command's changes", ErrUnavailable)
	}
	if c.Layer, err = newLayer(d.Layers, ws); err != nil {
		return nil, err
	}
	args = append(args, "--bind", filepath.Join(c.Layer.dir, "merged"), ws)
	git, err := gitView(ctx, ws, data)
	if err != nil {
		return nil, err
	}
	args = append(args, git...)
	args = append(args, "--chdir", ws)
	for _, kv := range [][2]string{
		{"PATH", strings.Join(append(path, "/usr/local/bin", "/usr/bin", "/bin"), ":")},
		{"HOME", "/tmp/home"}, {"TMPDIR", "/tmp"}, {"USER", "dev"}, {"LANG", "C.UTF-8"}, {"TERM", "dumb"}, {"NO_COLOR", "1"},
		// There is no network. Say so early instead of waiting for time-outs.
		{"npm_config_offline", "true"}, {"npm_config_update_notifier", "false"}, {"PIP_NO_INDEX", "1"}, {"PIP_DISABLE_PIP_VERSION_CHECK", "1"},
		{"GOPROXY", "off"}, {"GOTOOLCHAIN", "local"}, {"GIT_TERMINAL_PROMPT", "0"}, {"GIT_PAGER", "cat"}, {"PAGER", "cat"},
	} {
		args = append(args, "--setenv", kv[0], kv[1])
	}
	for k, v := range spec.Env {
		args = append(args, "--setenv", k, v)
	}
	// This fixed script runs inside. It reports that every mount is in place, closes the pipe, and only
	// then starts the command.
	args = append(args, "--", "/usr/bin/bash", "--noprofile", "--norc", "-c", `printf `+readyMark+` >&"$0" && eval "exec $0>&-" && exec "$@"`, ready)
	args = append(args, spec.Command...)

	if err := closeInheritedFDsOnExec(); err != nil {
		return nil, err
	}
	full, env := d.Limits.wrap(c.Layer.command(append([]string{bin}, args...)))
	c.Cmd = exec.CommandContext(ctx, full[0], full[1:]...)
	c.Env = env // almost nothing: keeps host variables out of the sandbox's /proc entry
	c.ExtraFiles = c.files
	return c, nil
}

// ---- What may be shown

func contains(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

func (d CommandDriver) refuse(path string) error {
	for _, p := range d.Private {
		if contains(p, path) || contains(path, p) {
			return fmt.Errorf("%w: %s holds private files", ErrUnsupported, path)
		}
	}
	for _, p := range d.Protected {
		if contains(path, p) {
			return fmt.Errorf("%w: %s contains %s, so everything in it would be exposed", ErrUnsupported, path, p)
		}
	}
	for _, p := range []string{"/etc", "/proc", "/sys", "/dev", "/run", "/boot", "/var/run", "/var/lib"} {
		if contains(p, path) {
			return fmt.Errorf("%w: %s is a system directory", ErrUnsupported, path)
		}
	}
	if path == "/" || path == "/mnt" || path == "/tmp" || path == "/home" || path == "/var" || path == "/usr" {
		return fmt.Errorf("%w: %s is too broad", ErrUnsupported, path)
	}
	return nil
}

const v9fsMagic = 0x01021997

// CheckWorkspace returns the real path of a workspace that commands may be confined to, or says why not.
func (d CommandDriver) CheckWorkspace(dir string) (string, error) {
	ws, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	if err := d.refuse(ws); err != nil {
		return "", err
	}
	// Windows drives answer to other spellings of a name, such as .GIT or GIT~1. A mount protects one
	// spelling only, so .git could not be protected there.
	var fs syscall.Statfs_t
	if err := syscall.Statfs(ws, &fs); err != nil {
		return "", err
	}
	if fs.Type == v9fsMagic {
		return "", fmt.Errorf("%w: %s is on a Windows drive, where .git cannot be protected; use a copy inside WSL", ErrUnsupported, ws)
	}
	real, err := os.Lstat(filepath.Join(ws, ".git"))
	if err != nil {
		return "", fmt.Errorf("%w: %s is not the root of a git repository", ErrUnsupported, ws)
	}
	for _, other := range []string{".GIT", ".Git", "GIT~1"} {
		if fi, err := os.Lstat(filepath.Join(ws, other)); err == nil && os.SameFile(fi, real) {
			return "", fmt.Errorf("%w: %s ignores upper and lower case, so .git cannot be protected", ErrUnsupported, ws)
		}
	}
	return ws, nil
}

// credentialNames are directories and files that mark a place where logins are kept.
var credentialNames = []string{".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker", ".claude", ".codex", ".gemini", ".netrc", ".npmrc", ".git-credentials", ".config/gh", ".config/gcloud"}

// CheckToolchain returns the real path of a directory that may be shown to commands, or says why not.
func (d CommandDriver) CheckToolchain(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("%w: toolchain %q is not an absolute path", ErrUnsupported, dir)
	}
	p, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("%w: toolchain %s does not exist", ErrUnsupported, dir)
	}
	if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%w: toolchain %s is not a directory", ErrUnsupported, dir)
	}
	if err := d.refuse(p); err != nil {
		return "", err
	}
	if contains("/mnt", p) {
		return "", fmt.Errorf("%w: toolchain %s is on a Windows drive", ErrUnsupported, dir)
	}
	for _, n := range credentialNames {
		if _, err := os.Lstat(filepath.Join(p, n)); err == nil || strings.Contains(p+"/", "/"+n+"/") {
			return "", fmt.Errorf("%w: toolchain %s holds logins (%s)", ErrUnsupported, dir, n)
		}
	}
	return p, nil
}

func (d CommandDriver) toolchains() ([]string, error) {
	var out []string
	for _, t := range d.Toolchains {
		p, err := d.CheckToolchain(t)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, nil
}

// ---- Git

// gitView replaces .git with a read-only one made of only what inspecting history needs. Remotes (which can
// hold tokens), hooks, reflogs and other worktrees are left out, and the configuration is written afresh.
func gitView(ctx context.Context, ws string, data func(string) (string, error)) ([]string, error) {
	d, err := hostgit.Find(ws)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	dir, args := filepath.Join(ws, ".git"), []string{}
	if d.Linked {
		dir = "/run/agctl-git"
		fd, err := data("gitdir: " + dir + "\n")
		if err != nil {
			return nil, err
		}
		args = append(args, "--ro-bind-data", fd, filepath.Join(ws, ".git"))
	}
	fd, err := data(hostgit.SafeConfig(ctx, d))
	if err != nil {
		return nil, err
	}
	args = append(args, "--size", "65536", "--tmpfs", dir, "--ro-bind-data", fd, dir+"/config")
	for name, p := range d.Parts() {
		args = append(args, "--ro-bind", p, dir+"/"+name)
	}
	return append(args, "--remount-ro", dir), nil
}

var errPipeTooLarge = errors.New("too much data for a pipe")

// pipeWith returns the reading end of a pipe that holds b.
func pipeWith(b []byte) (*os.File, error) {
	if len(b) > 32<<10 {
		return nil, errPipeTooLarge
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer w.Close()
	if _, err := w.Write(b); err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}
