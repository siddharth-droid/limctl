//go:build windows

package realplaces

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// find must not use KnownFolderPath: it works out the AppData folders from USERPROFILE.
func find() (places, error) {
	home, err := windows.GetCurrentProcessToken().GetUserProfileDirectory()
	if err != nil {
		return places{}, err
	}
	at := []string{home, filepath.Join(home, "AppData", "Local"), filepath.Join(home, "AppData", "Roaming")}
	// What Windows set at sign-in, in case the folders were moved.
	if k, err := registry.OpenKey(registry.CURRENT_USER, "Volatile Environment", registry.QUERY_VALUE); err == nil {
		defer k.Close()
		for _, n := range []string{"USERPROFILE", "LOCALAPPDATA", "APPDATA"} {
			if v, _, err := k.GetStringValue(n); err == nil && filepath.IsAbs(v) {
				at = append(at, v)
			}
		}
	}
	p := places{bases: at}
	for i := 0; i+2 < len(at); i += 3 {
		for _, d := range []string{".claude", ".codex", ".gemini", ".vscode"} {
			p.private = append(p.private, filepath.Join(at[i], d))
		}
		p.private = append(p.private, filepath.Join(at[i+1], "limctl"), filepath.Join(at[i+1], "agctl"), filepath.Join(at[i+1], "Programs"), filepath.Join(at[i+2], "npm"))
	}
	return p, nil
}

func fromEnvironment() map[string]string {
	home := os.Getenv("USERPROFILE")
	return map[string]string{"USERPROFILE": home, "LOCALAPPDATA": os.Getenv("LOCALAPPDATA"), "APPDATA": os.Getenv("APPDATA"),
		"CLAUDE_CONFIG_DIR": or("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude")), "CODEX_HOME": or("CODEX_HOME", filepath.Join(home, ".codex"))}
}
