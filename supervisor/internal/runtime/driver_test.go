//go:build linux

package runtime

import (
	"context"
	"errors"
	"os"
	"testing"
)

func TestDriversFailClosed(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	// A stand-in that only answers --version, so these checks also run where bwrap is not installed.
	fake := f.root + "/bwrap"
	must(t, os.WriteFile(fake, []byte("#!/bin/sh\necho bubblewrap 0.9.0\n"), 0o755))
	old := f.root + "/bwrap-old"
	must(t, os.WriteFile(old, []byte("#!/bin/sh\necho bubblewrap 0.6.1\n"), 0o755))
	spec := func(dir string, req ...Guarantee) Spec {
		return Spec{Worktree: dir, Command: []string{"true"}, Require: req}
	}
	expect := func(name string, d Driver, s Spec, want error) {
		t.Helper()
		if cmd, err := d.Prepare(ctx, s); cmd != nil || !errors.Is(err, want) {
			t.Errorf("%s: got cmd=%v err=%v, want %v", name, cmd, err, want)
		}
	}

	if _, err := (BwrapDriver{Path: fake}).Prepare(ctx, spec(f.wt)); err != nil {
		t.Fatalf("supported worktree refused: %v", err)
	}
	expect("missing bwrap", BwrapDriver{Path: f.root + "/none"}, spec(f.wt), ErrUnavailable)
	expect("old bwrap", BwrapDriver{Path: old}, spec(f.wt), ErrUnavailable)
	expect("native driver asked to isolate", NativeDriver{}, spec(f.wt, NetworkNone), ErrUnsupported)
	expect("unknown guarantee", BwrapDriver{Path: fake}, spec(f.wt, "perfect_security"), ErrUnsupported)
	expect("main checkout", BwrapDriver{Path: fake}, spec(f.repo), ErrUnsupported)
	expect("subdirectory", BwrapDriver{Path: fake}, spec(f.outside), ErrUnsupported)

	mustGit(t, f.repo, "branch", "agent/a/other")
	expect("shared branch namespace", BwrapDriver{Path: fake}, spec(f.wt), ErrUnsupported)
	mustGit(t, f.repo, "branch", "-D", "agent/a/other")
	mustGit(t, f.repo, "config", "core.hooksPath", f.wt+"/.husky")
	expect("hooks inside worktree", BwrapDriver{Path: fake}, spec(f.wt), ErrUnsupported)
	mustGit(t, f.repo, "config", "--unset", "core.hooksPath")
	mustGit(t, f.repo, "config", "extensions.worktreeConfig", "true")
	expect("per-worktree config", BwrapDriver{Path: fake}, spec(f.wt), ErrUnsupported)

	if d, err := Select("docker", NativeDriver{}, BwrapDriver{}); d != nil || !errors.Is(err, ErrUnavailable) {
		t.Errorf("unknown driver must not fall back, got %v %v", d, err)
	}
}
