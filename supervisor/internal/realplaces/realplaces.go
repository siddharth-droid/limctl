// Package realplaces recognises the folders that belong to the person at this computer: where limctl is installed, and
// where Claude Code, Codex and Antigravity keep their settings and logins. Tests use it to refuse to run against them.
//
// It asks the operating system where they are, and not the environment. The environment is what a test may have
// forgotten to change.
package realplaces

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// places are the real folders. bases may hold a test's folder, but must not be one, or lie in one. Nothing may
// lie in private.
type places struct{ bases, private []string }

// windowsPrivate finds the same folders of Windows users from inside WSL. limctl was called agctl before 0.5.
var windowsPrivate = regexp.MustCompile(`(?i)^/mnt/[a-z]/users/[^/]+(/(\.claude|\.codex|\.gemini|appdata/local/(agctl|limctl)|appdata/local/programs)(/.*)?|/appdata/(local|roaming))?/?$`)

// resolve follows links as far as the path exists.
func resolve(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	if d := filepath.Dir(p); d != p {
		return filepath.Join(resolve(d), filepath.Base(p))
	}
	return p
}

func inside(dir, p string) bool {
	if runtime.GOOS == "windows" {
		dir, p = strings.ToLower(dir), strings.ToLower(p)
	}
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Check returns an error if one of the targets, given by name, is a real folder.
func Check(targets map[string]string) error {
	real, err := find()
	if err != nil {
		return fmt.Errorf("cannot tell where the real folders are: %w", err)
	}
	return real.check(targets)
}

func (r places) check(targets map[string]string) error {
	var bad []string
	for name, t := range targets {
		if !filepath.IsAbs(t) {
			bad = append(bad, fmt.Sprintf("%s is not set to a full path", name))
			continue
		}
		p := resolve(t)
		hit := runtime.GOOS != "windows" && windowsPrivate.MatchString(p)
		for _, b := range r.bases {
			hit = hit || inside(p, resolve(b))
		}
		for _, b := range r.private {
			hit = hit || inside(resolve(b), p)
		}
		if hit {
			bad = append(bad, fmt.Sprintf("%s is a real folder of this computer's user", name))
		}
	}
	slices.Sort(bad)
	if len(bad) > 0 {
		return errors.New("not isolated: " + strings.Join(bad, "; "))
	}
	return nil
}

// Isolated checks every folder that limctl and the programs it asks would use with the present environment.
func Isolated() error { return Check(fromEnvironment()) }

func or(name, otherwise string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return otherwise
}
