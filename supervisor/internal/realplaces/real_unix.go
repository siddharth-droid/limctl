//go:build unix

package realplaces

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
)

func find() (places, error) {
	u, err := user.LookupId(strconv.Itoa(os.Getuid())) // user.Current would believe $HOME
	if err != nil {
		return places{}, err
	}
	p := places{bases: []string{u.HomeDir, filepath.Join(u.HomeDir, ".config"), filepath.Join(u.HomeDir, ".local/state")}}
	for _, d := range []string{".claude", ".codex", ".gemini", ".local/bin", ".local/state/agent-supervisor", ".config/agent-supervisor"} {
		p.private = append(p.private, filepath.Join(u.HomeDir, d))
	}
	return p, nil
}

func fromEnvironment() map[string]string {
	home := os.Getenv("HOME")
	return map[string]string{"HOME": home, "CLAUDE_CONFIG_DIR": or("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude")), "CODEX_HOME": or("CODEX_HOME", filepath.Join(home, ".codex")),
		"XDG_CONFIG_HOME": or("XDG_CONFIG_HOME", filepath.Join(home, ".config")), "XDG_STATE_HOME": or("XDG_STATE_HOME", filepath.Join(home, ".local/state"))}
}
