package codexlimits

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// npm keeps the program itself in a package of its own, in one of these places, depending on the version of npm and
// of Codex.
var npmPrograms = []string{
	"node_modules/@openai/codex/node_modules/@openai/codex-win32-*/vendor/*/*/codex.exe",
	"node_modules/@openai/codex-win32-*/vendor/*/*/codex.exe",
	"node_modules/@openai/codex/vendor/*/*/codex.exe",
}

// Places are the folders of a Windows user in which Codex can be.
type Places struct{ Path, Home, Local, Roaming string }

// Find lists the Codex programs of a Windows user, the one a terminal would start first. broken tells that npm has
// Codex installed without its program. Codex.cmd, which npm puts into the PATH, is never run: that would need a
// Windows shell.
func Find(in Places) (programs []string, broken bool) {
	add := func(p string) bool {
		fi, err := os.Stat(p)
		if err != nil || !fi.Mode().IsRegular() {
			return false
		}
		if !slices.Contains(programs, p) {
			programs = append(programs, p)
		}
		return true
	}
	// Names in a folder that match; the folder itself is never taken for a pattern.
	match := func(dir, pattern string) (out []string) {
		names, _ := fs.Glob(os.DirFS(dir), pattern)
		for _, n := range names {
			out = append(out, filepath.Join(dir, filepath.FromSlash(n)))
		}
		return
	}
	dirs := filepath.SplitList(in.Path)
	if in.Roaming != "" {
		dirs = append(dirs, filepath.Join(in.Roaming, "npm"))
	}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) || add(filepath.Join(dir, "codex.exe")) {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, "codex.cmd")); err != nil {
			continue
		}
		found := false
		for _, pattern := range npmPrograms {
			for _, p := range match(dir, pattern) {
				found = add(p) || found
			}
		}
		broken = broken || !found
	}
	if in.Local != "" {
		add(filepath.Join(in.Local, "Programs", "OpenAI", "Codex", "bin", "codex.exe"))
	}
	if in.Home != "" { // the extension of VS Code brings its own, which uses the same sign-in
		found := match(filepath.Join(in.Home, ".vscode", "extensions"), "openai.chatgpt-*/bin/windows-*/codex.exe")
		age := func(p string) int64 {
			if fi, err := os.Stat(p); err == nil {
				return fi.ModTime().UnixNano()
			}
			return 0
		}
		slices.SortStableFunc(found, func(a, b string) int { return strings.Compare(b, a) })
		slices.SortStableFunc(found, func(a, b string) int { return int(min(1, max(-1, age(b)-age(a)))) })
		for _, p := range found {
			add(p)
		}
	}
	return programs, broken && len(programs) == 0
}
