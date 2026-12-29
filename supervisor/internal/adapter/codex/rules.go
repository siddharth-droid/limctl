package codex

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SavedRules reports command rules that Codex would apply. A rule that allows a command, which is what "always
// allow" in Codex saves, makes Codex run it outside its sandbox without asking anybody. The app-server of
// Codex 0.177.3 has no way to leave them out, and what a rule means cannot be told for certain without
// running it, so any rule at all counts.
func SavedRules(codexHome string) error {
	if codexHome == "" {
		codexHome = os.Getenv("CODEX_HOME")
	}
	if codexHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		codexHome = filepath.Join(home, ".codex")
	}
	for _, dir := range []string{filepath.Join(codexHome, "rules"), "/etc/codex/rules"} {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("Codex's saved command rules in %s cannot be read", dir)
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".rules") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				return fmt.Errorf("Codex's saved command rules in %s cannot be read", dir)
			}
			for _, line := range strings.Split(string(b), "\n") {
				if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
					return fmt.Errorf("Codex has saved command rules in %s. They can let commands run outside its sandbox without asking you, and limctl cannot switch them off. Move that file away to use Codex here", filepath.Join(dir, e.Name()))
				}
			}
		}
	}
	return nil
}
