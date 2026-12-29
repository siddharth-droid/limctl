// Package conversation holds what users and agents said, normalized across providers.
//
// Content lives in memory, bounded, and disappears with the supervisor. It is written to disk only for
// sessions the user chose to save. Model reasoning is never recorded.
package conversation

import (
	"context"
	"sync"
	"time"
)

type Kind string

const (
	User      Kind = "user"
	Assistant Kind = "assistant"
	ToolCall  Kind = "tool"
	Notice    Kind = "notice" // errors and other provider messages meant for the user
)

type Status string

const (
	Streaming   Status = "streaming"
	Complete    Status = "complete"
	Interrupted Status = "interrupted"
)

// FileState separates what an agent wants to do from what the provider says it did.
type FileState string

const (
	Proposed FileState = "proposed"
	Applied  FileState = "applied"
	Declined FileState = "declined"
	Failed   FileState = "failed"
	Unknown  FileState = "unknown"
)

// File is one file touched by a tool call, as reported by the provider.
type File struct {
	Path     string    `json:"path"`
	Action   string    `json:"action"` // read | create | modify | delete
	State    FileState `json:"state"`
	MovePath string    `json:"move_path,omitempty"`
	Diff     string    `json:"diff,omitempty"`
}

// Tool describes a tool call.
type Tool struct {
	Name     string `json:"name"`
	Input    string `json:"input"` // command, path or pattern
	Output   string `json:"output,omitempty"`
	Clipped  bool   `json:"output_clipped,omitempty"`
	Status   string `json:"status"` // waiting (for approval) | running | succeeded | failed | denied | unknown
	ExitCode *int   `json:"exit_code,omitempty"`
	Files    []File `json:"files,omitempty"`
	Notes    []Note `json:"notes,omitempty"`
}

// Note is something the supervisor wants a person to know about a tool call.
type Note struct {
	Kind  string   `json:"kind"` // runs_later | not_kept | conflict | failed
	Paths []string `json:"paths"`
}

// Item is one entry of a conversation.
type Item struct {
	ID      string    `json:"id"`
	Kind    Kind      `json:"kind"`
	Status  Status    `json:"status"`
	Text    string    `json:"text,omitempty"`
	Clipped bool      `json:"clipped,omitempty"`
	Tool    *Tool     `json:"tool,omitempty"`
	At      time.Time `json:"at"`

	rev int64
}

// Rev changes whenever the item does.
func (i Item) Rev() int64 { return i.rev }

const (
	maxText       = 256 << 10
	maxOutput     = 64 << 10
	maxDiff       = 128 << 10
	maxItems      = 500
	maxPerSession = 4 << 20
	maxTotal      = 64 << 20
	overhead      = 256
)

func (i *Item) size() int {
	n := overhead + len(i.Text)
	if i.Tool != nil {
		n += len(i.Tool.Input) + len(i.Tool.Output)
		for _, f := range i.Tool.Files {
			n += overhead + len(f.Path) + len(f.Diff)
		}
	}
	return n
}

// clip keeps the start and end of long text: the end of command output usually matters most.
func clip(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	const mark = "\n\n[… middle left out …]\n\n"
	head := limit / 3
	return validPrefix(s[:head]) + mark + validSuffix(s[len(s)-(limit-head-len(mark)):]), true
}

func validPrefix(s string) string {
	for i := 0; i < 4 && len(s) > 0 && s[len(s)-1]&0xC0 == 0x80; i++ {
		s = s[:len(s)-1]
	}
	if len(s) > 0 && s[len(s)-1] >= 0xC0 {
		s = s[:len(s)-1]
	}
	return s
}

func validSuffix(s string) string {
	for len(s) > 0 && s[0]&0xC0 == 0x80 {
		s = s[1:]
	}
	return s
}

func (i *Item) bound() {
	if s, cut := clip(i.Text, maxText); cut {
		i.Text, i.Clipped = s, true
	}
	if i.Tool == nil {
		return
	}
	i.Tool.Input, _ = clip(i.Tool.Input, maxOutput)
	if s, cut := clip(i.Tool.Output, maxOutput); cut {
		i.Tool.Output, i.Tool.Clipped = s, true
	}
	for k := range i.Tool.Files {
		i.Tool.Files[k].Diff, _ = clip(i.Tool.Files[k].Diff, maxDiff)
	}
}

type log struct {
	items   []*Item
	byID    map[string]*Item
	bytes   int
	touched int64 // revision of the last change
	trimmed bool  // earlier items were dropped
	saved   bool
	loaded  bool
	subs    map[chan struct{}]bool
}

// Store keeps the conversations of all sessions.
type Store struct {
	mu      sync.Mutex
	logs    map[string]*log
	bytes   int
	rev     int64
	history *History // nil: saving is unavailable
	onError func(error)
}

// New returns a store that uses history for the sessions the user chose to save.
func New(history *History, onError func(error)) *Store {
	if onError == nil {
		onError = func(error) {}
	}
	return &Store{logs: map[string]*log{}, history: history, onError: onError}
}

func (s *Store) log(session string) *log {
	l := s.logs[session]
	if l == nil {
		l = &log{byID: map[string]*Item{}, subs: map[chan struct{}]bool{}}
		s.logs[session] = l
	}
	if !l.loaded {
		l.loaded = true
		if s.history != nil {
			items, saved, err := s.history.load(session)
			if err != nil {
				s.onError(err)
			}
			l.saved = saved
			for _, it := range items {
				s.rev++
				it.rev = s.rev
				l.items, l.byID[it.ID] = append(l.items, it), it
				l.bytes += it.size()
				s.bytes += it.size()
			}
			l.touched = s.rev
		}
	}
	return l
}

// Recorder writes to one session. A nil Recorder discards everything.
type Recorder struct {
	store   *Store
	session string
}

// For returns a recorder bound to one session.
func (s *Store) For(session string) *Recorder { return &Recorder{s, session} }

// Update creates or changes one item. fn must not keep the item.
func (r *Recorder) Update(id string, kind Kind, fn func(*Item)) {
	if r == nil || id == "" {
		return
	}
	s := r.store
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.log(r.session)
	it := l.byID[id]
	if it == nil {
		it = &Item{ID: id, Kind: kind, Status: Streaming, At: time.Now().UTC()}
		if kind == ToolCall {
			it.Tool = &Tool{Status: "running"}
		}
		l.items, l.byID[id] = append(l.items, it), it
	} else {
		l.bytes -= it.size()
		s.bytes -= it.size()
	}
	fn(it)
	it.bound()
	s.rev++
	it.rev, l.touched = s.rev, s.rev
	l.bytes += it.size()
	s.bytes += it.size()
	s.trim(l)
	if l.saved && it.Status != Streaming {
		if err := s.history.put(r.session, it); err != nil {
			s.onError(err)
		}
	}
	l.notify()
}

// SetToolStatus changes the status of a tool call that has not finished.
func (r *Recorder) SetToolStatus(id, status string) {
	r.Update(id, ToolCall, func(i *Item) {
		if i.Status == Streaming {
			i.Tool.Status = status
		}
	})
}

// Say adds a finished message.
func (r *Recorder) Say(id string, kind Kind, text string) {
	r.Update(id, kind, func(i *Item) { i.Text, i.Status = text, Complete })
}

// Finish marks an existing item complete.
func (r *Recorder) Finish(id string) {
	if r == nil {
		return
	}
	r.store.mu.Lock()
	it := r.store.log(r.session).byID[id]
	r.store.mu.Unlock()
	if it != nil {
		r.Update(id, it.Kind, func(i *Item) { i.Status = Complete })
	}
}

// Settle closes items the provider never finished. Tools are settled only when the run or turn was cut
// short; a turn that ended normally may leave one working.
func (r *Recorder) Settle(cutShort bool) {
	if r == nil {
		return
	}
	r.store.mu.Lock()
	var open []*Item
	for _, it := range r.store.log(r.session).items {
		if it.Status == Streaming && (it.Kind != ToolCall || cutShort) {
			open = append(open, it)
		}
	}
	r.store.mu.Unlock()
	for _, it := range open {
		r.Update(it.ID, it.Kind, func(i *Item) {
			i.Status = Interrupted
			if i.Tool != nil {
				i.Tool.Status = "unknown"
				for k := range i.Tool.Files {
					if i.Tool.Files[k].State == Proposed {
						i.Tool.Files[k].State = Unknown
					}
				}
			}
		})
	}
}

func (l *log) notify() {
	for ch := range l.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (s *Store) drop(l *log) {
	it := l.items[0]
	l.items[0] = nil
	l.items = l.items[1:]
	delete(l.byID, it.ID)
	l.bytes -= it.size()
	s.bytes -= it.size()
	l.trimmed = true
}

// trim enforces the limits, dropping oldest entries first: of this session, then of the session that
// has been quiet longest.
func (s *Store) trim(current *log) {
	for len(current.items) > 1 && (len(current.items) > maxItems || current.bytes > maxPerSession) {
		s.drop(current)
	}
	for s.bytes > maxTotal {
		var oldest *log
		for _, l := range s.logs {
			if l != current && len(l.items) > 0 && (oldest == nil || l.touched < oldest.touched) {
				oldest = l
			}
		}
		if oldest == nil {
			return
		}
		s.drop(oldest)
	}
}

// Snapshot is a copy of one conversation.
type Snapshot struct {
	Items   []Item
	Trimmed bool
	Saved   bool
}

// Get copies a session's conversation.
func (s *Store) Get(session string) Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.log(session)
	out := Snapshot{Items: make([]Item, 0, len(l.items)), Trimmed: l.trimmed, Saved: l.saved}
	for _, it := range l.items {
		c := *it
		if it.Tool != nil {
			t := *it.Tool
			t.Files = append([]File(nil), t.Files...)
			c.Tool = &t
		}
		out.Items = append(out.Items, c)
	}
	return out
}

// Subscribe signals after changes to one session only.
func (s *Store) Subscribe(session string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	s.log(session).subs[ch] = true
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.log(session).subs, ch)
		s.mu.Unlock()
	}
}

// SetSaved starts or stops saving a session. Starting writes what is still in memory; stopping deletes
// what was written and keeps the copy in memory.
func (s *Store) SetSaved(ctx context.Context, session string, save bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.history == nil {
		return errNoHistory
	}
	l := s.log(session)
	if l.saved == save {
		return nil
	}
	var items []*Item
	if save {
		for _, it := range l.items {
			if it.Status != Streaming {
				items = append(items, it)
			}
		}
	}
	if err := s.history.setSaved(ctx, session, save, items); err != nil {
		return err
	}
	l.saved = save
	l.touched = s.rev
	l.notify()
	return nil
}

// ChangedFiles returns, for each session, the paths it reported as applied changes.
func (s *Store) ChangedFiles(sessions []string) map[string]map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]map[string]bool{}
	for _, id := range sessions {
		for _, it := range s.log(id).items {
			if it.Tool == nil {
				continue
			}
			for _, f := range it.Tool.Files {
				if f.State != Applied || f.Action == "read" {
					continue
				}
				for _, p := range []string{f.Path, f.MovePath} {
					if p == "" {
						continue
					}
					if out[p] == nil {
						out[p] = map[string]bool{}
					}
					out[p][id] = true
				}
			}
		}
	}
	return out
}
