package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"agent-supervisor/internal/config"
	"agent-supervisor/internal/runtime"
)

// setup finds the agents, checks that they start, and saves their locations. It never touches the
// agents' own configuration or login.
func setup(args []string) error {
	path, err := config.DefaultPath()
	if err != nil {
		return err
	}
	c, err := config.Load(path)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	fs.StringVar(&c.ClaudeBin, "claude-bin", c.ClaudeBin, "claude executable")
	fs.StringVar(&c.CodexBin, "codex-bin", c.CodexBin, "codex executable")
	fs.StringVar(&c.CodexHome, "codex-home", c.CodexHome, "CODEX_HOME to use for Codex")
	fs.StringVar(&c.Bwrap, "bwrap", c.Bwrap, "bubblewrap program that isolates approved commands")
	fs.Func("toolchain", "directory that isolated commands can read, such as a Node.js installation; can be repeated", func(p string) error {
		p, err := filepath.Abs(p)
		if err == nil && !slices.Contains(c.Toolchains, p) {
			c.Toolchains = append(c.Toolchains, p)
		}
		return err
	})
	_ = fs.Parse(args)

	found := 0
	for _, a := range []struct {
		name string
		bin  *string
	}{{"claude", &c.ClaudeBin}, {"codex", &c.CodexBin}} {
		if *a.bin == "" {
			if p, err := exec.LookPath(a.name); err == nil && !strings.HasPrefix(p, "/mnt/") {
				*a.bin = p
			}
		}
		if *a.bin == "" {
			fmt.Printf("%-7s not found; set it with: limctl setup --%s-bin <path>\n", a.name, a.name)
			continue
		}
		if *a.bin, err = filepath.Abs(*a.bin); err != nil {
			return err
		}
		if dir := interpreterDir(*a.bin); dir != "" && !slices.Contains(c.ExtraPath, dir) {
			c.ExtraPath = append(c.ExtraPath, dir)
		}
		cmd := exec.Command(*a.bin, "--version")
		cmd.Env = append(os.Environ(), "PATH="+strings.Join(append(slices.Clone(c.ExtraPath), os.Getenv("PATH")), ":"))
		if c.CodexHome != "" {
			cmd.Env = append(cmd.Env, "CODEX_HOME="+c.CodexHome)
		}
		out, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("%s does not start: %w", *a.bin, err)
		}
		fmt.Printf("%-7s %s  (%s)\n", a.name, strings.TrimSpace(string(out)), *a.bin)
		found++
	}
	if found == 0 {
		return errors.New("no agent found, so nothing was saved")
	}
	if err := isolation(&c); err != nil {
		return err
	}
	if err := config.Save(path, c); err != nil {
		return err
	}
	fmt.Printf("\nSaved to %s\nStart with: limctl\n", path)
	return nil
}

// isolation reports whether approved commands can be isolated. Commands cannot be run in isolation without
// it, so a problem is worth knowing now, but it does not stop the setup.
func isolation(c *config.Config) error {
	if c.Bwrap == "" {
		if p, err := exec.LookPath("bwrap"); err == nil {
			c.Bwrap = p
		}
	}
	d := runtime.CommandDriver{Path: c.Bwrap}
	if home, err := os.UserHomeDir(); err == nil {
		d.Protected = []string{home}
	}
	for _, t := range c.Toolchains {
		p, err := d.CheckToolchain(t)
		if err != nil {
			return err
		}
		fmt.Printf("%-7s %s\n", "tools", p)
	}
	for _, dir := range c.ExtraPath {
		if t := filepath.Dir(dir); filepath.Base(dir) == "bin" && !slices.Contains(c.Toolchains, t) {
			fmt.Printf("%-7s isolated commands cannot see %s; to allow that: limctl setup --toolchain %s\n", "note", t, t)
		}
	}
	if c.Bwrap == "" {
		fmt.Printf("%-7s not found, so commands cannot be isolated; install bubblewrap, or: limctl setup --bwrap <path>\n", "bwrap")
		return nil
	}
	fmt.Printf("%-7s %s\n", "bwrap", c.Bwrap)
	return nil
}

// interpreterDir returns where a script's `#!/usr/bin/env x` interpreter lives, if that is not a
// standard directory. Node installed through nvm is the usual case.
func interpreterDir(bin string) string {
	f, err := os.Open(bin)
	if err != nil {
		return ""
	}
	defer f.Close()
	line, _ := bufio.NewReader(f).ReadString('\n')
	name, ok := strings.CutPrefix(strings.TrimSpace(line), "#!/usr/bin/env ")
	if !ok {
		return ""
	}
	p, err := exec.LookPath(name)
	if err != nil || slices.Contains([]string{"/usr/bin", "/bin", "/usr/local/bin"}, filepath.Dir(p)) {
		return ""
	}
	return filepath.Dir(p)
}
