// Package runtime launches agent commands through pluggable isolation drivers.
//
// A driver states which guarantees it enforces. A launch names the guarantees it requires, and fails
// if the chosen driver cannot meet them. There is no fallback to another driver.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
)

// Guarantee is a property enforced by the kernel for the whole process tree, not merely configured.
type Guarantee string

const (
	WriteConfined    Guarantee = "write_confined"     // writes reach only the worktree, its branch and the shared object store
	ReadConfined     Guarantee = "read_confined"      // host files outside the mounts are unreadable
	GitHostExecSafe  Guarantee = "git_host_exec_safe" // cannot plant hooks/config the host's git would run
	SiblingRefsSafe  Guarantee = "sibling_refs_safe"  // cannot move other branches or worktrees; can still delete their objects
	NetworkNone      Guarantee = "network_none"       // no IP, abstract-socket or vsock access
	EnvScrubbed      Guarantee = "env_and_fds_scrubbed"
	ProcessContained Guarantee = "process_contained" // cannot see or signal host processes; everything dies with the session
	WSLInteropHidden Guarantee = "wsl_interop_hidden"
)

// ErrUnavailable means the driver cannot run in this environment.
var ErrUnavailable = errors.New("isolation driver unavailable")

// ErrUnsupported means the driver runs here but cannot provide what this launch needs.
var ErrUnsupported = errors.New("isolation not supported for this launch")

// Spec describes one command to run for an agent session.
type Spec struct {
	Worktree string
	Command  []string
	Env      map[string]string // complete environment for isolating drivers; nothing is inherited
	Require  []Guarantee
}

// Driver prepares a command. The caller starts it and owns its lifecycle.
type Driver interface {
	ID() string
	// Enforces lists guarantees demonstrated by this repository's isolation tests. Protection that a
	// provider merely reports about itself does not belong here.
	Enforces() []Guarantee
	Prepare(ctx context.Context, spec Spec) (*exec.Cmd, error)
	// HostsLiveAgents reports whether an agent can reach its provider from inside this driver.
	HostsLiveAgents() bool
}

// Select returns the driver with exactly this ID, or an error.
func Select(id string, drivers ...Driver) (Driver, error) {
	for _, d := range drivers {
		if d.ID() == id {
			return d, nil
		}
	}
	return nil, fmt.Errorf("%w: no driver %q", ErrUnavailable, id)
}

func checkRequired(d Driver, spec Spec) error {
	if len(spec.Command) == 0 || spec.Worktree == "" {
		return errors.New("spec needs a worktree and a command")
	}
	for _, g := range spec.Require {
		if !slices.Contains(d.Enforces(), g) {
			return fmt.Errorf("%w: driver %s does not enforce %s", ErrUnsupported, d.ID(), g)
		}
	}
	return nil
}

// NativeDriver (Driver 0) runs the provider unwrapped and leaves isolation to the provider's own
// sandbox. The supervisor enforces nothing itself, so any required guarantee is refused.
type NativeDriver struct{}

func (NativeDriver) ID() string            { return "native-agent-sandbox" }
func (NativeDriver) Enforces() []Guarantee { return nil }

func (NativeDriver) HostsLiveAgents() bool { return true }

func (d NativeDriver) Prepare(ctx context.Context, spec Spec) (*exec.Cmd, error) {
	if err := checkRequired(d, spec); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, spec.Command[0], spec.Command[1:]...)
	cmd.Dir = spec.Worktree
	return cmd, nil
}
