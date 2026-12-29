package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"agent-supervisor/internal/conversation"
	"agent-supervisor/internal/supervisor"
)

type conversationView struct {
	Items   []conversation.Item `json:"items"`
	Trimmed bool                `json:"trimmed"`
	Saved   bool                `json:"saved"`
}

func (s *Server) conversation(_ http.ResponseWriter, r *http.Request) (any, error) {
	id := r.PathValue("id")
	if _, err := s.sup.Store.GetSession(r.Context(), id); err != nil {
		return nil, err
	}
	g := s.sup.Conversations.Get(id)
	return conversationView(g), nil
}

// patch updates one item. When Item is nil the item only grew: append Text and Output to it.
type patch struct {
	ID     string             `json:"id"`
	Item   *conversation.Item `json:"item,omitempty"`
	Text   string             `json:"text,omitempty"`
	Output string             `json:"output,omitempty"`
}

type conversationUpdate struct {
	Reset   bool     `json:"reset,omitempty"` // forget everything first
	Patches []patch  `json:"patches"`
	Gone    []string `json:"gone,omitempty"` // dropped by the retention limit
	Trimmed bool     `json:"trimmed"`
	Saved   bool     `json:"saved"`
}

// diffItems computes what a client that has `sent` needs in order to match `now`.
func diffItems(sent map[string]conversation.Item, now []conversation.Item) (patches []patch, gone []string) {
	patches = []patch{}
	seen := map[string]bool{}
	for _, it := range now {
		seen[it.ID] = true
		old, had := sent[it.ID]
		if had && old.Rev() == it.Rev() {
			continue
		}
		if had && grew(old, it) {
			p := patch{ID: it.ID, Text: it.Text[len(old.Text):]}
			if it.Tool != nil {
				p.Output = it.Tool.Output[len(old.Tool.Output):]
			}
			patches = append(patches, p)
		} else {
			patches = append(patches, patch{ID: it.ID, Item: &it})
		}
		sent[it.ID] = it
	}
	for id := range sent {
		if !seen[id] {
			gone = append(gone, id)
			delete(sent, id)
		}
	}
	return patches, gone
}

// grew reports whether the only change is appended text or output.
func grew(old, now conversation.Item) bool {
	if old.Status != conversation.Streaming || now.Status != conversation.Streaming || !strings.HasPrefix(now.Text, old.Text) || now.Clipped != old.Clipped || (old.Tool == nil) != (now.Tool == nil) {
		return false
	}
	if now.Tool == nil {
		return true
	}
	a, b := *old.Tool, *now.Tool
	return strings.HasPrefix(b.Output, a.Output) && a.Status == b.Status && a.Input == b.Input && a.Name == b.Name && a.Clipped == b.Clipped && len(a.Files) == 0 && len(b.Files) == 0 && a.ExitCode == b.ExitCode
}

// conversationStream sends one session's conversation, then its changes, as they happen. A stream never
// carries another session's content.
func (s *Server) conversationStream(w http.ResponseWriter, r *http.Request) (any, error) {
	ctx, id := r.Context(), r.PathValue("id")
	if _, err := s.sup.Store.GetSession(ctx, id); err != nil {
		return nil, err
	}
	changes, unsubscribe := s.sup.Conversations.Subscribe(id)
	defer unsubscribe()
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	send := func(name string, v any) bool {
		b, err := json.Marshal(v)
		if err != nil {
			return false
		}
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
		return err == nil && rc.Flush() == nil
	}
	sent := map[string]conversation.Item{}
	first := true
	beat := time.NewTicker(15 * time.Second)
	defer beat.Stop()
	for {
		g := s.sup.Conversations.Get(id)
		u := conversationUpdate{Reset: first, Trimmed: g.Trimmed, Saved: g.Saved}
		u.Patches, u.Gone = diffItems(sent, g.Items)
		first = false
		if !send("conversation", u) {
			return nil, nil
		}
		for waiting := true; waiting; {
			select {
			case <-changes:
				waiting = false
			case <-beat.C:
				if !s.auth.valid(bearer(r)) || !send("ping", struct{}{}) {
					return nil, nil
				}
			case <-ctx.Done():
				return nil, nil
			}
		}
		select { // gather a burst of small deltas into one message
		case <-time.After(40 * time.Millisecond):
		case <-ctx.Done():
			return nil, nil
		}
	}
}

func (s *Server) setSaved(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Save *bool }
	if err := readBody(r, &in); err != nil {
		return nil, err
	}
	if in.Save == nil {
		return nil, supervisor.InvalidInput("save is required")
	}
	id := r.PathValue("id")
	if _, err := s.sup.Store.GetSession(r.Context(), id); err != nil {
		return nil, err
	}
	return done, s.sup.Conversations.SetSaved(r.Context(), id, *in.Save)
}

func (s *Server) setPreferences(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		SaveConversations *bool `json:"save_conversations"`
		ClaudeStatus      *bool `json:"observe_claude_status"`
	}
	if err := readBody(r, &in); err != nil {
		return nil, err
	}
	if in.SaveConversations == nil && in.ClaudeStatus == nil {
		return nil, supervisor.InvalidInput("a preference is required")
	}
	if in.SaveConversations != nil && s.sup.ObserverOnly() {
		return nil, supervisor.ErrObserverOnly
	}
	if in.SaveConversations != nil {
		if err := s.sup.History.SetSaveByDefault(*in.SaveConversations); err != nil {
			return nil, err
		}
	}
	if in.ClaudeStatus != nil {
		return done, s.sup.SetClaudeStatus(*in.ClaudeStatus)
	}
	return done, nil
}

func (s *Server) files(_ http.ResponseWriter, r *http.Request) (any, error) {
	return s.sup.WorkspaceChanges(r.Context(), r.PathValue("id"))
}

func (s *Server) fileDiff(_ http.ResponseWriter, r *http.Request) (any, error) {
	d, clipped, err := s.sup.WorkspaceDiff(r.Context(), r.PathValue("id"), r.URL.Query().Get("path"))
	return map[string]any{"diff": d, "clipped": clipped}, err
}
