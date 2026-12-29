//go:build linux

// Command limctl-testenv runs an experiment so that it cannot find the developer's own logins or settings
// by accident, and reports afterwards whether any of them changed.
//
//	limctl-testenv -profile DIR [-codex-home DIR] [-claude-home DIR] [-allow-default codex,claude] -- command...
//
// Everything a provider reads by default points into the profile. Using a real login has to be asked for by
// naming its directory, and naming a default directory also needs -allow-default.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "limctl-testenv:", err)
	}
	os.Exit(code)
}

func run(args []string) (int, error) {
	fs := flag.NewFlagSet("limctl-testenv", flag.ContinueOnError)
	var o options
	fs.StringVar(&o.profile, "profile", "", "directory for this experiment; created if missing")
	fs.StringVar(&o.codex, "codex-home", "", "use this CODEX_HOME instead of an empty one")
	fs.StringVar(&o.claude, "claude-home", "", "use this Claude Code configuration instead of an empty one")
	allow := fs.String("allow-default", "", "providers whose default directory may be used: codex, claude")
	if err := fs.Parse(args); err != nil {
		return 2, nil
	}
	if fs.NArg() == 0 {
		return 2, errors.New("no command given")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return 2, err
	}
	o.home, o.allow = home, strings.Split(*allow, ",")
	env, err := o.environment(os.Environ())
	if err != nil {
		return 2, err
	}
	places := defaults(home)
	before := fingerprint(places)
	c := exec.Command(fs.Arg(0), fs.Args()[1:]...)
	c.Env, c.Stdin, c.Stdout, c.Stderr = env, os.Stdin, os.Stdout, os.Stderr
	runErr := c.Run()
	code := 1
	if c.ProcessState != nil {
		code = c.ProcessState.ExitCode()
		runErr = nil
	}
	changed := compare(before, fingerprint(places))
	for _, line := range changed {
		fmt.Fprintln(os.Stderr, "limctl-testenv: changed during the run:", line)
	}
	if len(changed) == 0 {
		fmt.Fprintln(os.Stderr, "limctl-testenv: no default settings changed")
	} else if code == 0 {
		fmt.Fprintln(os.Stderr, "limctl-testenv: your own sessions may be the cause; nothing was put back")
		code = 3
	}
	return code, runErr
}

type options struct {
	profile, codex, claude, home string
	allow                        []string
}

func inside(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// real follows links as far as the path exists, so that a link to a default directory is recognised.
func real(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	if d := filepath.Dir(p); d != p {
		return filepath.Join(real(d), filepath.Base(p))
	}
	return p
}

var loginFile = map[string]string{"codex": "auth.json", "claude": ".credentials.json"}

// sharedLogin refuses a folder that seems to hold a copy of the default login, or a link to it. A provider renews a
// login by replacing it, and the old one may then no longer count. With two copies, the first to be renewed signs the
// other one out. Only the size and the identity of the files are looked at. A copy that has been renewed since is not
// recognised.
func sharedLogin(name, std, dir string) error {
	if dir == std {
		return nil
	}
	theirs, err := os.Lstat(filepath.Join(dir, loginFile[name]))
	if err != nil {
		return nil // no login there
	}
	usual, err := os.Stat(filepath.Join(std, loginFile[name]))
	if theirs.Mode()&os.ModeSymlink != 0 || err == nil && (os.SameFile(theirs, usual) || theirs.Size() == usual.Size()) {
		return fmt.Errorf("the login in %s seems to be a copy of your own, or a link. When one of the two is renewed, the other can stop working. Sign in there separately", dir)
	}
	return nil
}

// environment validates the profile and returns the complete environment for the command.
func (o options) environment(base []string) ([]string, error) {
	if !filepath.IsAbs(o.profile) {
		return nil, errors.New("-profile must be an absolute path")
	}
	profile := real(filepath.Clean(o.profile))
	std := map[string]string{"codex": real(filepath.Join(o.home, ".codex")), "claude": real(filepath.Join(o.home, ".claude"))}
	if inside(profile, real(o.home)) {
		return nil, errors.New("the profile must not contain your home directory")
	}
	for name, d := range std {
		if inside(d, profile) {
			return nil, fmt.Errorf("the profile must not be inside the default directory of %s", name)
		}
	}
	set := map[string]string{
		"HOME": profile + "/home", "CODEX_HOME": profile + "/codex", "CLAUDE_CONFIG_DIR": profile + "/claude",
		"XDG_CONFIG_HOME": profile + "/home/.config", "XDG_STATE_HOME": profile + "/home/.local/state", "XDG_CACHE_HOME": profile + "/home/.cache", "XDG_DATA_HOME": profile + "/home/.local/share",
		// A tmux server that is already running keeps its own environment, and ignores the caller's.
		"TMUX_TMPDIR": profile + "/tmux",
	}
	for name, given := range map[string]string{"codex": o.codex, "claude": o.claude} {
		if given == "" {
			continue
		}
		d := real(filepath.Clean(given))
		if fi, err := os.Stat(d); !filepath.IsAbs(given) || err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("-%s-home must be an existing directory", name)
		}
		if (inside(std[name], d) || inside(d, std[name])) && !slices.Contains(o.allow, name) {
			return nil, fmt.Errorf("%s is the default directory of %s; add -allow-default %s if you mean it", given, name, name)
		}
		if err := sharedLogin(name, std[name], d); err != nil {
			return nil, err
		}
		set[map[string]string{"codex": "CODEX_HOME", "claude": "CLAUDE_CONFIG_DIR"}[name]] = d
	}
	for _, k := range []string{"HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "TMUX_TMPDIR"} {
		if err := os.MkdirAll(set[k], 0o700); err != nil {
			return nil, err
		}
	}
	var env []string
	for _, e := range base {
		k, _, _ := strings.Cut(e, "=")
		_, replaced := set[k]
		secret := strings.HasSuffix(k, "_API_KEY") || strings.HasSuffix(k, "_TOKEN") || strings.HasPrefix(k, "ANTHROPIC_") || strings.HasPrefix(k, "OPENAI_") || strings.HasPrefix(k, "CLAUDE")
		if !replaced && !secret && k != "TMUX" {
			env = append(env, e)
		}
	}
	for k, v := range set {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)
	return env, nil
}

type place struct {
	path   string
	secret bool // only its time of change is looked at, never its content or size
	list   bool // a directory: the names directly inside
}

// defaults lists where providers keep settings, on Linux and, under WSL, on Windows.
func defaults(home string) []place {
	homes := []string{home}
	if w, _ := filepath.Glob("/mnt/c/Users/*/.claude"); len(w) > 0 {
		for _, p := range w {
			homes = append(homes, filepath.Dir(p))
		}
	}
	var out []place
	for i, h := range homes {
		for _, p := range []string{".claude/settings.json", ".claude/settings.local.json", ".codex/config.toml", ".codex/hooks.json", ".gemini/antigravity-cli/settings.json", ".gemini/config/hooks.json", ".gitconfig"} {
			out = append(out, place{path: filepath.Join(h, p)})
		}
		for _, p := range []string{".claude/.credentials.json", ".codex/auth.json"} {
			out = append(out, place{path: filepath.Join(h, p), secret: true})
		}
		if i == 0 {
			out = append(out, place{path: filepath.Join(h, ".codex"), list: true}, place{path: filepath.Join(h, ".claude"), list: true})
		}
	}
	return out
}

func fingerprint(places []place) map[string]string {
	out := map[string]string{}
	for _, p := range places {
		fi, err := os.Stat(p.path)
		switch {
		case err != nil:
			out[p.path] = "absent"
		case p.list:
			entries, _ := os.ReadDir(p.path)
			names := []string{}
			for _, e := range entries {
				names = append(names, e.Name())
			}
			out[p.path] = "entries " + strings.Join(names, ", ")
		case p.secret:
			out[p.path] = "login, last changed " + fi.ModTime().UTC().Format(time.RFC3339Nano)
		default:
			b, err := os.ReadFile(p.path)
			if err != nil {
				out[p.path] = "unreadable"
				continue
			}
			sum := sha256.Sum256(b)
			out[p.path] = "settings " + hex.EncodeToString(sum[:8])
		}
	}
	return out
}

func compare(before, after map[string]string) (changed []string) {
	for p, b := range before {
		if a := after[p]; a != b {
			changed = append(changed, fmt.Sprintf("%s (%s -> %s)", p, b, a))
		}
	}
	sort.Strings(changed)
	return changed
}
