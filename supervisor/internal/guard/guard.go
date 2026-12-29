// Package guard decides which files an agent may not write, because a program on this computer reads them
// and runs what they say without asking again.
//
// Blocked files act on their own: opening the folder in an editor, starting an agent, or a shell prompt that
// shows the git branch is enough. Files that run only when a person uses them are allowed, with a warning.
package guard

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// blocked names, at any depth: git's own directory, and the project settings of coding agents, which can
// define hooks and servers.
var blocked = map[string]bool{".git": true, ".claude": true, ".mcp.json": true, ".codex": true, ".agents": true, ".gemini": true, ".antigravity": true, ".cursor": true}

// short matches the names Windows makes up for long ones: CLAUDE~1, MCP~1.JSO, or CL3F2A~1 when many are alike.
var short = regexp.MustCompile(`^([^.~]{1,6})~[0-9]+(\.[^.]{0,3})?$`)

func shortened(n string) bool {
	m := short.FindStringSubmatch(n)
	if m == nil {
		return false
	}
	for b := range blocked {
		b, _, _ = strings.Cut(b[1:], ".") // mcp.json
		if b = b[:min(6, len(b))]; m[1] == b || len(m[1]) == 6 && m[1][:2] == b[:2] && hash.MatchString(m[1][2:]) {
			return true
		}
	}
	return false
}

var hash = regexp.MustCompile(`^[0-9a-f]{4}$`)

// plain undoes spellings that some file systems treat as the same name.
func plain(name string) string { return strings.ToLower(strings.TrimRight(name, ". ")) }

func parts(rel string) []string {
	return strings.FieldsFunc(rel, func(r rune) bool { return r == '/' || r == '\\' })
}

// Name reports whether a file or directory of this name is blocked wherever it is.
func Name(name string) bool {
	n := plain(name)
	return blocked[n] || strings.HasPrefix(n, "git~") || shortened(n)
}

// Path reports whether any part of a relative path is blocked.
func Path(rel string) bool {
	for _, p := range parts(rel) {
		if Name(p) {
			return true
		}
	}
	return false
}

// GitLike reports whether a directory with these entries is a git directory, whatever its name. git accepts
// one as a repository, with its configuration, as soon as someone works inside it.
func GitLike(has func(name string) bool) bool {
	return has("HEAD") && (has("commondir") || has("objects") && has("refs"))
}

// GitParts are the entries that make a directory a git directory.
var GitParts = map[string]bool{"HEAD": true, "commondir": true, "objects": true, "refs": true}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// Target reports whether writing to path, an absolute path as the agent gave it, would reach a blocked file
// of the workspace, following the links that exist now. root must be a real path.
func Target(root, path string) bool { return target(root, path, nil) }

// target is Target for a file that is written together with others, which are given by their real paths.
func target(root, path string, together map[string]bool) bool {
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	path = filepath.Clean(path)
	real, rest := path, ""
	for {
		r, err := filepath.EvalSymlinks(real)
		if err == nil {
			real = filepath.Join(r, rest)
			break
		}
		if fi, err := os.Lstat(real); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return true // a link to something that does not exist yet
		}
		if real == "/" {
			break
		}
		real, rest = filepath.Dir(real), filepath.Join(filepath.Base(real), rest)
	}
	for _, p := range []string{path, real} {
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			continue // outside: Claude Code itself refuses that
		}
		if Path(rel) || Linked(root, rel) {
			return true
		}
	}
	// A directory that is, or with this file would become, a git directory.
	rel, err := filepath.Rel(root, real)
	if err != nil || strings.HasPrefix(rel, "..") {
		return false
	}
	seg := parts(rel)
	for i := range seg {
		dir := filepath.Join(append([]string{root}, seg[:i]...)...)
		if i > 0 && GitLike(func(n string) bool { p := filepath.Join(dir, n); return n == seg[i] || together[p] || exists(p) }) {
			return true
		}
	}
	return false
}

// Set says why a set of files, which one approval would change together, may not be changed; empty if it may.
// Paths are as the agent gave them. Everything that cannot be determined for certain is a reason to refuse.
func Set(root string, paths []string) string {
	together := map[string]bool{}
	reals := make([]string, len(paths))
	for i, p := range paths {
		if !filepath.IsAbs(p) || strings.ContainsRune(p, 0) {
			return "a path is not absolute, so the file it means is not certain"
		}
		dir, err := existing(filepath.Clean(p))
		if err != nil {
			return "it cannot be determined which file a path leads to"
		}
		rel, err := filepath.Rel(root, dir)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
			return "it would change something outside the project"
		}
		reals[i] = dir
		for ; dir != root; dir = filepath.Dir(dir) {
			together[dir] = true
		}
	}
	for i, p := range paths {
		if target(root, p, together) || target(root, reals[i], together) {
			return "it would change files that programs on this computer act on by themselves, such as .git, .claude, .mcp.json or .codex"
		}
		fi, err := os.Lstat(reals[i])
		if err != nil {
			continue // new
		}
		if !fi.Mode().IsRegular() {
			return "it would change something that is not an ordinary file"
		}
		if links(fi) > 1 {
			return "a file has more than one name, so what else would change is not certain"
		}
	}
	return ""
}

// existing resolves the links in a path of which the last parts may not exist yet.
func existing(path string) (string, error) {
	rest := ""
	for {
		r, err := filepath.EvalSymlinks(path)
		if err == nil {
			return filepath.Join(r, rest), nil
		}
		if _, lerr := os.Lstat(path); lerr == nil || !os.IsNotExist(err) || path == "/" {
			return "", err // a link to nowhere, a loop, or a directory that cannot be read
		}
		path, rest = filepath.Dir(path), filepath.Join(filepath.Base(path), rest)
	}
}

// Linked reports whether rel lies in a directory that a blocked name at the root links to. A project may keep
// its real settings elsewhere and link to them.
func Linked(root, rel string) bool {
	for n := range blocked {
		p := filepath.Join(root, n)
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			continue
		}
		r, err := filepath.EvalSymlinks(p)
		if err != nil {
			continue
		}
		to, err := filepath.Rel(root, r)
		if err == nil && to != "." && !strings.HasPrefix(to, "..") && (rel == to || strings.HasPrefix(rel, to+"/")) {
			return true
		}
	}
	return false
}

// Runs reports whether a file is one that runs code when a person uses it in the usual way: builds, opens a
// task, enters the directory with direnv, or commits. Instructions that agents read when they start count too.
func Runs(rel string) bool {
	seg := parts(rel)
	for _, d := range seg[:max(len(seg)-1, 0)] {
		switch strings.ToLower(d) {
		case ".vscode", ".idea", ".husky", ".githooks", ".devcontainer", ".github", ".gitlab":
			return true
		}
	}
	n := strings.ToLower(filepath.Base(rel))
	switch n {
	case "agents.md", "agents.override.md", "claude.md", "claude.local.md", "gemini.md",
		".envrc", "package.json", "makefile", "gnumakefile", "justfile", "taskfile.yml", "taskfile.yaml", "rakefile", "cmakelists.txt", "build.gradle", "build.gradle.kts",
		"pom.xml", "setup.py", "conftest.py", "noxfile.py", "tox.ini", "build.rs", "dockerfile", "docker-compose.yml", "compose.yaml", "compose.yml", ".pre-commit-config.yaml",
		"lefthook.yml", ".gitattributes", ".npmrc", ".yarnrc.yml", ".gitlab-ci.yml", "devcontainer.json", ".bashrc", ".profile", ".tool-versions", "mise.toml", ".mise.toml":
		return true
	}
	return strings.HasSuffix(n, ".mk") || strings.HasSuffix(n, ".code-workspace")
}
