// Package config reads the user's settings, so that starting limctl needs no flags.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Config is stored as JSON. It holds paths only, never credentials.
type Config struct {
	ClaudeBin string `json:"claude_bin,omitempty"`
	CodexBin  string `json:"codex_bin,omitempty"`
	CodexHome string `json:"codex_home,omitempty"`
	// ExtraPath is put before PATH for agents, for example the directory of the node that runs Codex.
	ExtraPath []string `json:"extra_path,omitempty"`
	Addr      string   `json:"addr,omitempty"`
	StateDir  string   `json:"state_dir,omitempty"`
	Discover  *bool    `json:"discover,omitempty"`
	// Bwrap is the bubblewrap program that isolates approved commands. Empty: search PATH.
	Bwrap string `json:"bwrap,omitempty"`
	// Toolchains are directories that isolated commands can read, such as an installation of Node.js.
	Toolchains []string `json:"toolchains,omitempty"`
	// ApprovalMinutes is how long a request waits for a decision before it counts as declined. 0: the default.
	ApprovalMinutes int `json:"approval_minutes,omitempty"`
}

// Limits for ApprovalMinutes. An agent waits all that time, so it is not open-ended.
const (
	DefaultApprovalMinutes = 5
	MaxApprovalMinutes     = 60
)

// DefaultPath follows the XDG base directory convention.
func DefaultPath() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "agent-supervisor", "config.json"), nil
}

// Load reads the file. A missing file is an empty configuration.
func Load(path string) (Config, error) {
	var c Config
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	// It names programs to run, so nobody else may be able to change it.
	for _, p := range []string{path, filepath.Dir(path)} {
		if fi, err = os.Stat(p); err != nil {
			return c, err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if fi.Mode().Perm()&0o022 != 0 || ok && int(st.Uid) != os.Getuid() {
			return c, fmt.Errorf("%s can be changed by other users; run: chmod go-w '%s'", p, p)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, c.check()
}

func (c Config) check() error {
	if c.ApprovalMinutes != 0 && (c.ApprovalMinutes < 1 || c.ApprovalMinutes > MaxApprovalMinutes) {
		return fmt.Errorf("approval_minutes must be between 1 and %d", MaxApprovalMinutes)
	}
	for name, p := range map[string]string{"claude_bin": c.ClaudeBin, "codex_bin": c.CodexBin, "codex_home": c.CodexHome, "state_dir": c.StateDir, "bwrap": c.Bwrap} {
		if p != "" && !filepath.IsAbs(p) {
			return fmt.Errorf("%s must be an absolute path", name)
		}
	}
	for _, p := range c.Toolchains {
		if !filepath.IsAbs(p) {
			return errors.New("toolchains entries must be absolute paths")
		}
	}
	for _, p := range c.ExtraPath {
		if !filepath.IsAbs(p) {
			return errors.New("extra_path entries must be absolute paths")
		}
	}
	return nil
}

// Save writes the file with owner-only access.
func Save(path string, c Config) error {
	if err := c.check(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
