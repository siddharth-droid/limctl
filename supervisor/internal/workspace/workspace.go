// Package workspace reports what changed in a git working tree, without changing anything and without
// claiming who changed it.
package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"agent-supervisor/internal/hostgit"
)

// Change is one file that differs from the base commit. Path is relative to the root.
type Change struct {
	Path      string `json:"path"`
	Action    string `json:"action"` // create | modify | delete
	Added     int    `json:"added"`
	Removed   int    `json:"removed"`
	Binary    bool   `json:"binary,omitempty"`
	Untracked bool   `json:"untracked,omitempty"`
}

// Baseline is the state of a workspace when a session started.
type Baseline struct {
	Head  string            `json:"head"`
	Dirty map[string]string `json:"dirty"` // path -> content hash of files that already differed
}

const (
	maxFiles    = 500
	maxDiffSize = 512 << 10
	maxHashSize = 8 << 20
)

func run(ctx context.Context, root string, args ...string) ([]byte, error) {
	return hostgit.Run(ctx, root, args...)
}

var diffFlags = []string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames", "--ignore-submodules=all"}

// base returns the commit to compare with: where the session started, or HEAD if history has moved
// elsewhere since. "" means the repository has no commits.
func base(ctx context.Context, root, head string) string {
	if head != "" {
		if _, err := run(ctx, root, "merge-base", "--is-ancestor", head, "HEAD"); err == nil {
			return head
		}
	}
	out, err := run(ctx, root, "rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// Changes lists files that differ from the base, including untracked ones that are not ignored.
func Changes(ctx context.Context, root, head string) (list []Change, from string, more bool, err error) {
	from = base(ctx, root, head)
	byPath := map[string]*Change{}
	if from != "" {
		out, err := run(ctx, root, append(diffFlags, "--name-status", "-z", from, "--")...)
		if err != nil {
			return nil, from, false, fmt.Errorf("git diff: %w", err)
		}
		f := strings.Split(string(out), "\x00")
		for i := 0; i+1 < len(f); i += 2 {
			action := map[byte]string{'A': "create", 'D': "delete"}[f[i][0]]
			if action == "" {
				action = "modify"
			}
			byPath[f[i+1]] = &Change{Path: f[i+1], Action: action}
		}
		out, err = run(ctx, root, append(diffFlags, "--numstat", "-z", from, "--")...)
		if err != nil {
			return nil, from, false, fmt.Errorf("git diff: %w", err)
		}
		for _, rec := range strings.Split(string(out), "\x00") {
			p := strings.SplitN(rec, "\t", 3)
			if len(p) != 3 || byPath[p[2]] == nil {
				continue
			}
			c := byPath[p[2]]
			c.Binary = p[0] == "-"
			c.Added, _ = strconv.Atoi(p[0])
			c.Removed, _ = strconv.Atoi(p[1])
		}
	}
	out, err := run(ctx, root, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, from, false, fmt.Errorf("git ls-files: %w", err)
	}
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" || strings.HasSuffix(p, "/") { // a nested repository
			continue
		}
		if c := byPath[p]; c != nil { // deleted from the index but still there
			c.Action = "modify"
			continue
		}
		if len(byPath) > maxFiles {
			break
		}
		c := &Change{Path: p, Action: "create", Untracked: true}
		if text, binary, err := readFile(root, p); err == nil {
			c.Binary = binary
			if !binary && text != "" {
				c.Added = strings.Count(strings.TrimSuffix(text, "\n"), "\n") + 1
			}
		}
		byPath[p] = c
	}
	for _, c := range byPath {
		list = append(list, *c)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Path < list[j].Path })
	if len(list) > maxFiles {
		return list[:maxFiles], from, true, nil
	}
	return list, from, false, nil
}

var errNotListed = errors.New("that file has no changes")

// Diff returns the unified diff of one changed file. path must be one that Changes lists, which also
// keeps it inside the workspace.
func Diff(ctx context.Context, root, head, path string) (diff string, clipped bool, err error) {
	list, from, _, err := Changes(ctx, root, head)
	if err != nil {
		return "", false, err
	}
	for _, c := range list {
		if c.Path != path {
			continue
		}
		if c.Binary {
			return "", false, nil
		}
		if c.Untracked {
			text, _, err := readFile(root, path)
			if err != nil {
				return "", false, err
			}
			if text != "" {
				lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
				diff = fmt.Sprintf("@@ -0,0 +1,%d @@\n+%s\n", len(lines), strings.Join(lines, "\n+"))
			}
		} else {
			out, err := run(ctx, root, append(diffFlags, from, "--", path)...)
			if err != nil {
				return "", false, err
			}
			diff = strings.ToValidUTF8(string(out), "\uFFFD")
			if i := strings.Index(diff, "\n@@ "); i >= 0 {
				diff = diff[i+1:]
			}
		}
		if len(diff) > maxDiffSize {
			return strings.ToValidUTF8(diff[:maxDiffSize], ""), true, nil
		}
		return diff, false, nil
	}
	return "", false, errNotListed
}

// readFile reads an untracked file without following symbolic links out of the workspace.
func readFile(root, rel string) (text string, binary bool, err error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return "", false, err
	}
	defer r.Close()
	fi, err := r.Lstat(filepath.FromSlash(rel))
	if err != nil {
		return "", false, err
	}
	if !fi.Mode().IsRegular() {
		return "", true, nil // links, sockets and devices are listed but not opened
	}
	f, err := r.Open(filepath.FromSlash(rel))
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxDiffSize+1))
	if err != nil {
		return "", false, err
	}
	probe := b[:min(len(b), 8000)]
	if bytes.IndexByte(probe, 0) >= 0 {
		return "", true, nil
	}
	if !utf8.Valid(b) {
		b = bytes.ToValidUTF8(b, []byte("\uFFFD"))
	}
	return string(b), false, nil
}

func hashFile(root, rel string) string {
	r, err := os.OpenRoot(root)
	if err != nil {
		return ""
	}
	defer r.Close()
	fi, err := r.Lstat(filepath.FromSlash(rel))
	if errors.Is(err, os.ErrNotExist) {
		return "absent"
	}
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxHashSize {
		return ""
	}
	f, err := r.Open(filepath.FromSlash(rel))
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// Capture records which files already differed, so they are not mistaken for the session's work.
func Capture(ctx context.Context, root string) (Baseline, error) {
	list, from, _, err := Changes(ctx, root, "")
	b := Baseline{Head: from, Dirty: map[string]string{}}
	for _, c := range list {
		b.Dirty[c.Path] = hashFile(root, c.Path)
	}
	return b, err
}

// Unchanged reports whether a file still has the content it had when the baseline was captured.
func (b Baseline) Unchanged(root, rel string) bool {
	h, ok := b.Dirty[rel]
	return ok && h != "" && h == hashFile(root, rel)
}
