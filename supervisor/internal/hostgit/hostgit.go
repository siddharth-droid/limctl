//go:build linux

// Package hostgit is the only way agctl runs git on this computer against a workspace.
//
// A repository can name programs for git to run: hooks, fsmonitor, filters, diff drivers, pagers, transports.
// An agent may have written that configuration, so git never gets to read it. Every call works on a private
// git directory whose configuration is written here; history, index and references come from the real one.
package hostgit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// Dirs are the directories behind a workspace's .git.
type Dirs struct {
	Git    string // HEAD and index
	Common string // objects, references and configuration
	Linked bool   // .git is a file: this is a linked worktree or a separated git directory
}

var ErrNotRepository = errors.New("not the root of a git repository")

// Find locates them by reading files. It runs nothing.
func Find(root string) (Dirs, error) {
	dot := filepath.Join(root, ".git")
	fi, err := os.Lstat(dot)
	if err != nil {
		return Dirs{}, ErrNotRepository
	}
	d := Dirs{Git: dot, Common: dot}
	switch {
	case fi.IsDir():
	case fi.Mode().IsRegular():
		p, err := pointer(dot, "gitdir: ")
		if err != nil {
			return Dirs{}, err
		}
		d = Dirs{Git: p, Common: p, Linked: true}
	default:
		return Dirs{}, fmt.Errorf("%w: .git is a link", ErrNotRepository)
	}
	if _, err := os.Lstat(filepath.Join(d.Git, "commondir")); err == nil {
		if d.Common, err = pointer(filepath.Join(d.Git, "commondir"), ""); err != nil {
			return Dirs{}, err
		}
	}
	if fi, err := os.Lstat(filepath.Join(d.Git, "HEAD")); err != nil || !fi.Mode().IsRegular() {
		return Dirs{}, ErrNotRepository
	}
	return d, nil
}

// pointer reads a one-line file that names a directory, relative to the file.
func pointer(file, prefix string) (string, error) {
	fi, err := os.Lstat(file)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 8192 {
		return "", ErrNotRepository
	}
	b, err := os.ReadFile(file)
	line, ok := strings.CutPrefix(strings.TrimRight(string(b), "\r\n"), prefix)
	if err != nil || !ok || line == "" || strings.ContainsAny(line, "\r\n\x00") {
		return "", ErrNotRepository
	}
	if !filepath.IsAbs(line) {
		line = filepath.Join(filepath.Dir(file), line)
	}
	return filepath.Clean(line), nil
}

var plainValue = regexp.MustCompile(`^(true|false|input|sha1|sha256|[0-9]{1,2})$`)

// SafeConfig writes a configuration with the few settings that change how files are read, and nothing that
// can name a program, a path or another repository.
func SafeConfig(ctx context.Context, d Dirs) string {
	set := map[string]string{}
	cmd := exec.CommandContext(ctx, "git", "config", "--no-includes", "--file", filepath.Join(d.Common, "config"), "-z", "--get-regexp", `^(core\.(filemode|ignorecase|autocrlf|symlinks)|extensions\.objectformat)$`)
	cmd.Dir, cmd.Env = "/", append(baseEnv(), "GIT_DIR=/nonexistent")
	if out, err := cmd.Output(); err == nil {
		for _, e := range strings.Split(string(out), "\x00") { // the last one wins, as in git
			if k, v, ok := strings.Cut(e, "\n"); ok && plainValue.MatchString(v) {
				set[k] = v
			}
		}
	}
	get := func(key string) string { return set[strings.ToLower(key)] }
	var b strings.Builder
	b.WriteString("[core]\n\tbare = false\n")
	for _, k := range []string{"fileMode", "ignoreCase", "autocrlf", "symlinks"} {
		if v := get("core." + k); v != "" {
			fmt.Fprintf(&b, "\t%s = %s\n", k, v)
		}
	}
	version := "0"
	if v := get("extensions.objectFormat"); v != "" {
		version = "1"
		fmt.Fprintf(&b, "[extensions]\n\tobjectFormat = %s\n", v)
	}
	fmt.Fprintf(&b, "[core]\n\trepositoryFormatVersion = %s\n", version)
	return b.String()
}

// Parts lists what may be taken from the real directories, by name. Links are never followed.
func (d Dirs) Parts() map[string]string {
	out := map[string]string{}
	for _, e := range []struct {
		from, name string
		dir        bool
	}{
		{d.Git, "HEAD", false}, {d.Git, "index", false}, {d.Common, "refs", true}, {d.Common, "objects", true},
		{d.Common, "packed-refs", false}, {d.Common, "shallow", false}, {d.Common, "info/exclude", false},
	} {
		p := filepath.Join(e.from, e.name)
		if fi, err := os.Lstat(p); err == nil && (e.dir && fi.IsDir() || !e.dir && fi.Mode().IsRegular()) {
			out[e.name] = p
		}
	}
	return out
}

// baseEnv drops everything that could steer git, including the user's own git settings: those may name
// programs that would then be given files an agent wrote.
func baseEnv() []string {
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") && !strings.HasPrefix(e, "SSH_") && !strings.HasPrefix(e, "XDG_CONFIG_HOME=") {
			env = append(env, e)
		}
	}
	return append(env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat", "GIT_OPTIONAL_LOCKS=0",
		"GIT_ALLOW_PROTOCOL=none", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1")
}

// Run runs one git command on the workspace.
func Run(ctx context.Context, root string, args ...string) ([]byte, error) {
	d, err := Find(root)
	if err != nil {
		return nil, err
	}
	private, err := os.MkdirTemp("", "agctl-git-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(private)
	if err := os.WriteFile(filepath.Join(private, "config"), []byte(SafeConfig(ctx, d)), 0o600); err != nil {
		return nil, err
	}
	_ = os.Mkdir(filepath.Join(private, "info"), 0o700)
	for name, p := range d.Parts() {
		if err := os.Symlink(p, filepath.Join(private, name)); err != nil {
			return nil, err
		}
	}
	// A linked HEAD would be read as a very old kind of symbolic reference.
	_ = os.Remove(filepath.Join(private, "HEAD"))
	head, err := os.ReadFile(filepath.Join(d.Git, "HEAD"))
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(private, "HEAD"), head, 0o600); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "git", append([]string{"--literal-pathspecs", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "core.quotePath=false"}, args...)...)
	cmd.Dir = root
	cmd.Env = append(baseEnv(), "GIT_DIR="+private, "GIT_WORK_TREE="+root)
	var errs bytes.Buffer
	cmd.Stderr = &errs
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("git %s: %w: %.200s", args[0], err, strings.TrimSpace(errs.String()))
	}
	return out, nil
}
