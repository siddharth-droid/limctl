// Package claudelimits reads the account limits that Claude Code gives to its status line command.
//
// Claude Code passes a JSON document to that command. It holds paths, session identifiers and more. Only the
// used percentage and the reset time of the two limits are ever kept. The document does not say which account
// it belongs to, nor when the limits were measured.
package claudelimits

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"time"
)

// Windows are the limits this package knows, by Claude Code's name, with their length.
var Windows = map[string]time.Duration{"five_hour": 5 * time.Hour, "seven_day": 7 * 24 * time.Hour}

// Window is one limit.
type Window struct {
	Used     float64 `json:"used_percent"`
	ResetsAt int64   `json:"resets_at"` // Unix seconds
	// ReceivedAt is when agctl last got this value from a new answer, in Unix milliseconds. Claude Code measured
	// it then or a little earlier, and does not say when.
	ReceivedAt int64 `json:"received_at,omitempty"`
	// Lower is a smaller value that another session reported since, when it cannot be told which of the two is
	// newer. The limit may have been lowered before its reset.
	Lower *float64 `json:"lower,omitempty"`
}

// Reading is everything that is stored.
type Reading struct {
	Version int               `json:"version"`
	Limits  map[string]Window `json:"limits"`
	// Sessions holds what each Claude Code session reported last, under a mark that cannot be traced back to it.
	Sessions map[string]Session `json:"sessions,omitempty"`
	Salt     string             `json:"salt,omitempty"` // random, for the marks
	// JumpedAt is when a report last did not fit the one before, perhaps because it is about another account.
	JumpedAt int64 `json:"jumped_at,omitempty"`
	// ClearedAt is when the user asked to forget everything before.
	ClearedAt int64 `json:"cleared_at,omitempty"`
	// DamagedAt is when a file that could not be read was set aside.
	DamagedAt int64 `json:"damaged_at,omitempty"`
}

var (
	// ErrNewer means that a later version of agctl wrote the file. It is left as it is.
	ErrNewer = errors.New("the stored readings come from a newer version of agctl")
	// ErrDamaged means that the file is not a reading.
	ErrDamaged = errors.New("the stored readings are damaged")
)

// Problem names the reason why Load failed, for the page. It is empty if there is just no file yet.
func Problem(err error) string {
	switch {
	case err == nil || errors.Is(err, fs.ErrNotExist):
		return ""
	case errors.Is(err, ErrNewer):
		return "newer"
	case errors.Is(err, ErrDamaged):
		return "damaged"
	}
	return "unreadable"
}

// Aside is where a damaged file is kept.
func Aside(path string) string { return path + ".damaged" }

// Session is the last report of one session.
type Session struct {
	Limits map[string]Window `json:"limits,omitempty"`
	// Worked is how long the session has waited for answers in total, in milliseconds. It grows with every answer
	// and with nothing else.
	Worked  int64 `json:"worked"`
	ShownAt int64 `json:"shown_at"` // when agctl last saw this report, in Unix milliseconds
}

// Report is what one run of the status line says.
type Report struct {
	Limits  map[string]Window
	Session string // Claude Code's own identifier. It is not stored.
	Worked  int64
}

const (
	version = 3
	// maxInput bounds what is looked at. The rest is passed on unread.
	maxInput = 1 << 20
	// jitter is how far two reset times of the same window may lie apart, in seconds.
	jitter = 60
	// apart is how long before a report something must have been seen to count as earlier, in milliseconds. Two
	// status lines that run at the same moment can be recorded in either order.
	apart = 1000
	// maxSessions and forgetAfter bound the memory. No window is longer than a week.
	maxSessions = 200
	forgetAfter = 8 * 24 * time.Hour
	// refresh is how often a mere repeat is written down, in milliseconds.
	refresh = 15_000
)

// Extract takes the limits out of a status line document. A limit that is missing, malformed, or whose window
// has ended is left out; it never becomes zero.
func Extract(doc []byte, now time.Time) Report {
	var in struct {
		Limits  json.RawMessage `json:"rate_limits"`
		Session string          `json:"session_id"`
		Cost    struct {
			Worked float64 `json:"total_api_duration_ms"`
		} `json:"cost"`
	}
	if json.Unmarshal(doc, &in) != nil {
		return Report{}
	}
	var limits map[string]json.RawMessage
	_ = json.Unmarshal(in.Limits, &limits)
	out := map[string]Window{}
	for name, length := range Windows {
		var w struct {
			Used  *float64 `json:"used_percentage"`
			Reset *float64 `json:"resets_at"`
		}
		if json.Unmarshal(limits[name], &w) != nil || w.Used == nil || w.Reset == nil {
			continue
		}
		left := *w.Reset - float64(now.Unix())
		if math.IsNaN(*w.Used) || *w.Used < 0 || *w.Used > 100 || left <= 0 || left > (length+time.Hour).Seconds() {
			continue
		}
		out[name] = Window{Used: *w.Used, ResetsAt: int64(*w.Reset), ReceivedAt: now.UnixMilli()}
	}
	return Report{Limits: out, Session: in.Session, Worked: int64(in.Cost.Worked)}
}

func sameWindow(a, b Window) bool {
	return a.ResetsAt-b.ResetsAt <= jitter && b.ResetsAt-a.ResetsAt <= jitter
}

// repeats reports whether every limit in a report was in an earlier one. Claude Code leaves a limit out once it
// has reset, so a repeat may hold less than the first time.
func repeats(report, earlier map[string]Window) bool {
	for name, w := range report {
		if o, had := earlier[name]; !had || o.Used != w.Used || o.ResetsAt != w.ResetsAt {
			return false
		}
	}
	return true
}

// Take adds a report and says whether the reading has to be stored again.
//
// Claude Code runs the command after an answer, but also when the mode or the size of the window changes, on a
// timer, and when a limit resets. A session without a new answer then repeats the numbers of its last one, for
// hours if need be. A report does not say when it was measured or for which account. What can be known is this:
//
//   - A session has a new answer when the time it worked has grown. Otherwise it repeats itself.
//   - An answer is newer than everything agctl had received when that session last showed something else.
//   - If one session's use goes down within a window, the limit was lowered before its reset.
//   - Within one window use otherwise only grows. So a higher number is newer than a lower one, and so is
//     everything that was measured with it.
//   - The windows of one account follow each other. A different reset time while the old window still runs means
//     another account, or a change by the provider. The reading says so, and changes over if the report is newer
//     for certain.
//
// A lower number that none of this explains leaves the stored one uncertain.
func (r *Reading) Take(report Report, now time.Time) (store bool) {
	at := now.UnixMilli()
	key := r.mark(report.Session)
	last, known := r.Sessions[key]
	if known && report.Worked < last.Worked && len(report.Limits) > 0 {
		return false // a run of the status line that was overtaken by a later one
	}
	if known && report.Worked == last.Worked && repeats(report.Limits, last.Limits) {
		if at-last.ShownAt < refresh {
			return false
		}
		last.ShownAt = at
		r.Sessions[key] = last
		return true
	}
	elsewhere := false // another session said the same: after /clear, Claude Code goes on under a new identifier
	for _, s := range r.Sessions {
		elsewhere = elsewhere || repeats(report.Limits, s.Limits)
	}
	r.remember(key, Session{Limits: maps.Clone(report.Limits), Worked: report.Worked, ShownAt: at}, now)
	if len(report.Limits) == 0 || !known && elsewhere {
		return true
	}

	after := func(received int64) bool { // was this session's answer measured after what was received then?
		return known && (last.ShownAt == received || last.ShownAt >= received+apart) // the same run, or clearly before
	}
	for name, w := range report.Limits {
		old, had := r.Limits[name]
		if !had || sameWindow(old, w) || old.ResetsAt <= now.Unix()+jitter { // about to end is as good as ended: clocks differ
			continue
		}
		before, reported := last.Limits[name]
		if after(old.ReceivedAt) || reported && !sameWindow(before, w) { // newer for certain, or changed before this session's eyes
			r.Limits = report.Limits
		}
		r.JumpedAt = at
		return true
	}
	newer := func(received int64) bool { // is this report newer than what was received then?
		if after(received) {
			return true
		}
		for name, w := range report.Limits {
			old, had := r.Limits[name]
			if had && old.ReceivedAt == received && sameWindow(old, w) && w.Used > old.Used {
				return true
			}
		}
		return false
	}
	next := map[string]Window{}
	for name, w := range report.Limits {
		old, had := r.Limits[name]
		if !had || !sameWindow(old, w) || w.Used > old.Used || newer(old.ReceivedAt) {
			next[name] = w
			continue
		}
		before, reported := last.Limits[name]
		inWindow := reported && sameWindow(before, w)
		switch {
		case w.Used == old.Used:
		case inWindow && w.Used < before.Used:
			next[name] = w // lowered before this session's eyes
		case inWindow, old.Used-w.Used <= 1:
			// This session's use went on growing: its answer was on the way while another one was faster. A
			// difference of one point is as likely that as anything else.
		default:
			old.Lower = &w.Used
			next[name] = old
		}
	}
	if r.Limits == nil {
		r.Limits = map[string]Window{}
	}
	maps.Copy(r.Limits, next)
	return true
}

// mark scrambles a session identifier. Without the salt, which clearing replaces, it means nothing.
func (r *Reading) mark(session string) string {
	if r.Salt == "" {
		r.Salt = rand.Text()
	}
	sum := sha256.Sum256([]byte(r.Salt + session))
	return hex.EncodeToString(sum[:6])
}

func (r *Reading) remember(key string, s Session, now time.Time) {
	r.Version = version
	if r.Sessions == nil {
		r.Sessions = map[string]Session{}
	}
	r.Sessions[key] = s
	maps.DeleteFunc(r.Sessions, func(_ string, s Session) bool { return s.ShownAt < now.Add(-forgetAfter).UnixMilli() })
	for len(r.Sessions) > maxSessions {
		oldest := key
		for k, s := range r.Sessions {
			if s.ShownAt < r.Sessions[oldest].ShownAt {
				oldest = k
			}
		}
		delete(r.Sessions, oldest)
	}
}

// Clear forgets everything received so far. It leaves a note of the time, so that agctl forgets its history too.
func Clear(path string, now time.Time) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	unlock, ok := waitLock(path + ".lock")
	if !ok {
		return errors.New("the readings are in use, please try again")
	}
	defer unlock()
	return write(path, Reading{Version: version, ClearedAt: now.UnixMilli()})
}

// Load reads a stored reading. It checks it like any other input.
func Load(path string) (Reading, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Reading{}, err
	}
	var r Reading
	var head struct { // first, because a later version may have changed the form of everything else
		Version *int `json:"version"`
	}
	if json.Unmarshal(b, &head) != nil || head.Version == nil || *head.Version < 1 {
		return Reading{}, ErrDamaged
	}
	if *head.Version > version {
		return Reading{}, ErrNewer
	}
	if json.Unmarshal(b, &r) != nil {
		return Reading{}, ErrDamaged
	}
	switch r.Version {
	case 1: // from before reports were compared; the next one replaces it
		return Reading{}, nil
	case 2: // from 0.4.1-alpha.1, which remembered reports without their sessions
		var old struct {
			Recent []map[string]Window `json:"recent"`
		}
		_ = json.Unmarshal(b, &old)
		r.Version, r.Sessions = version, map[string]Session{}
		for i, limits := range old.Recent {
			var at int64
			for _, w := range limits {
				at = max(at, w.ReceivedAt)
			}
			r.Sessions[fmt.Sprintf("alpha.1-%d", i)] = Session{Limits: limits, ShownAt: at}
		}
	}
	for name, w := range r.Limits {
		if Windows[name] == 0 || math.IsNaN(w.Used) || w.Used < 0 || w.Used > 100 || w.ResetsAt <= 0 || w.ReceivedAt <= 0 {
			delete(r.Limits, name)
		}
	}
	return r, nil
}

// record stores what a document says.
func record(path string, doc []byte, now time.Time) error {
	report := Extract(doc, now)
	if report.Session == "" && len(report.Limits) == 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	unlock, ok := waitLock(path + ".lock")
	if !ok {
		return nil
	}
	defer unlock()
	r, err := Load(path)
	switch {
	case err == nil || errors.Is(err, fs.ErrNotExist):
	case errors.Is(err, ErrDamaged):
		if err := os.Rename(path, Aside(path)); err != nil {
			return err
		}
		r = Reading{DamagedAt: now.UnixMilli()}
	default: // from a newer version, or held by another program at this moment: it must not be lost
		return err
	}
	if !r.Take(report, now) {
		return nil
	}
	return write(path, r)
}

// waitLock waits for other sessions that are storing at this moment, but not for long.
func waitLock(path string) (unlock func(), ok bool) {
	for range 20 {
		if unlock, ok = tryLock(path); ok {
			return unlock, true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return nil, false
}

// write replaces the store. It uses one fixed name beside it, because this process may be ended at any moment,
// and must not leave more and more behind. The caller holds the lock.
func write(path string, r Reading) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".new", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// replaceFile writes a complete file beside the old one and then puts it in place.
func replaceFile(path string, b []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".agctl-*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	err = errors.Join(err, f.Chmod(mode), f.Close())
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}
