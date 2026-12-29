package supervisor

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"

	"agent-supervisor/internal/recovery"
	"agent-supervisor/internal/workspace"
)

// WorkspaceFile is a change found in the workspace, with what is known about its origin.
type WorkspaceFile struct {
	workspace.Change
	// Origin is evidence, not proof:
	//   before        already changed when the session started, and untouched since
	//   this_session  this session reported changing the file
	//   other_session another session here reported it, and this one did not
	//   several       more than one session reported it
	//   unattributed  no agent reported it: the user, a command, or another program
	Origin   string   `json:"origin"`
	Sessions []string `json:"sessions,omitempty"` // other sessions that reported it
}

// WorkspaceChanges is the current difference between a session's workspace and where it started.
type WorkspaceChanges struct {
	Workspace string          `json:"workspace"`
	Base      string          `json:"base"`
	Baseline  bool            `json:"baseline"` // false: earlier changes cannot be told apart
	More      bool            `json:"more"`
	Files     []WorkspaceFile `json:"files"`
}

func (s *Supervisor) baseline(ctx context.Context, id string) (b workspace.Baseline, known bool) {
	raw, err := s.Store.Baseline(ctx, id)
	if err != nil || raw == "" || json.Unmarshal([]byte(raw), &b) != nil {
		return workspace.Baseline{}, false
	}
	return b, true
}

// WorkspaceChanges compares the workspace with its state when the session started.
func (s *Supervisor) WorkspaceChanges(ctx context.Context, id string) (WorkspaceChanges, error) {
	rec, err := s.Store.GetSession(ctx, id)
	if err != nil {
		return WorkspaceChanges{}, err
	}
	root := rec.WorktreePath
	b, known := s.baseline(ctx, id)
	list, from, more, err := workspace.Changes(ctx, root, b.Head)
	if err != nil {
		return WorkspaceChanges{}, conflict("the workspace could not be read: it may have been moved or deleted")
	}
	peers, err := s.Store.SessionsInWorkspace(ctx, root)
	if err != nil {
		return WorkspaceChanges{}, err
	}
	reported := s.Conversations.ChangedFiles(peers)
	out := WorkspaceChanges{Workspace: root, Base: from, Baseline: known, More: more, Files: []WorkspaceFile{}}
	for _, c := range list {
		f := WorkspaceFile{Change: c, Origin: "unattributed"}
		by := reported[filepath.Join(root, filepath.FromSlash(c.Path))]
		for peer := range by {
			if peer != id {
				f.Sessions = append(f.Sessions, peer)
			}
		}
		slices.Sort(f.Sessions)
		switch {
		case by[id] && len(f.Sessions) > 0:
			f.Origin = "several"
		case by[id]:
			f.Origin = "this_session"
		case len(f.Sessions) > 0:
			f.Origin = "other_session"
		case b.Unchanged(root, c.Path):
			f.Origin = "before"
		}
		out.Files = append(out.Files, f)
	}
	return out, nil
}

// WorkspaceDiff returns the current diff of one file listed by WorkspaceChanges.
func (s *Supervisor) WorkspaceDiff(ctx context.Context, id, path string) (diff string, clipped bool, err error) {
	rec, err := s.Store.GetSession(ctx, id)
	if err != nil {
		return "", false, err
	}
	b, _ := s.baseline(ctx, id)
	diff, clipped, err = workspace.Diff(ctx, rec.WorktreePath, b.Head, path)
	if err != nil {
		return "", false, conflict("%s", err)
	}
	return diff, clipped, nil
}

// agentProcesses are the agents' own helpers, as opposed to commands they run.
var agentProcesses = map[string]bool{"codex": true, "claude": true, "node": true, "MainThread": true, "bwrap": true, "codex-linux-san": true, "limctl": true}

// RunningCommands names commands an owned agent has running, whatever its turn state says. Interrupting
// a Codex turn, for example, leaves its command running.
func (s *Supervisor) RunningCommands(id string) []string {
	s.mu.Lock()
	run := s.live[id]
	s.mu.Unlock()
	names := []string{}
	if run == nil {
		return names
	}
	tree := recovery.Descendants(run.PID())
	parents := map[int]bool{}
	for _, p := range tree {
		parents[p.PPID] = true
	}
	for _, p := range tree {
		if !parents[p.PID] && !agentProcesses[p.Name] {
			names = append(names, p.Name)
		}
	}
	slices.Sort(names)
	return names
}
