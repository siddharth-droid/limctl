package realplaces

import (
	"fmt"
	"os"
	"path/filepath"
)

// Tests runs a package's tests with folders of their own. Nothing a test starts may find the developer's installation,
// logins or settings, whatever the test forgets to set. If that cannot be made sure, no test runs.
func Tests(run func() int) int {
	home, err := os.MkdirTemp("", "limctl-test-home-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(home)
	for k, d := range map[string]string{"HOME": "", "CODEX_HOME": "codex", "CLAUDE_CONFIG_DIR": "claude", "XDG_CONFIG_HOME": "config", "XDG_STATE_HOME": "state",
		"USERPROFILE": "", "LOCALAPPDATA": "local", "APPDATA": "roaming"} {
		_ = os.Setenv(k, filepath.Join(home, d))
	}
	if err := Isolated(); err != nil {
		fmt.Fprintln(os.Stderr, "The tests do not start:", err)
		return 1
	}
	return run()
}
