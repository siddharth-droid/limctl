package conversation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"time"

	_ "modernc.org/sqlite"

	"agent-supervisor/internal/redact"
)

var errNoHistory = errors.New("saving conversations is not available")

// History stores conversations the user chose to keep, in a file of its own so that it can be deleted
// without affecting session records.
type History struct{ db *sql.DB }

// OpenHistory opens or creates the file with owner-only access.
func OpenHistory(path string) (*History, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		"PRAGMA secure_delete=ON", // deleted conversations are overwritten, not just unlinked
		"PRAGMA journal_mode=DELETE",
		"PRAGMA foreign_keys=ON",
		`CREATE TABLE IF NOT EXISTS saved_sessions (session_id TEXT PRIMARY KEY, since_utc TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS items (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL REFERENCES saved_sessions(session_id) ON DELETE CASCADE,
			item_id TEXT NOT NULL, item_json TEXT NOT NULL, UNIQUE(session_id, item_id))`,
		`CREATE TABLE IF NOT EXISTS preferences (name TEXT PRIMARY KEY, value TEXT NOT NULL)`,
	} {
		if _, err := db.Exec(q); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return &History{db}, nil
}

func (h *History) Close() error { return h.db.Close() }

// SaveByDefault reports whether new sessions are saved. It is off until the user turns it on.
func (h *History) SaveByDefault() bool { return h.Flag("save_by_default") }

func (h *History) SetSaveByDefault(on bool) error { return h.SetFlag("save_by_default", on) }

// Flag reads a remembered yes-or-no choice. Every choice starts as no.
func (h *History) Flag(name string) bool {
	var v string
	_ = h.db.QueryRow(`SELECT value FROM preferences WHERE name = ?`, name).Scan(&v)
	return v == "yes"
}

// SetFlag remembers a yes-or-no choice.
func (h *History) SetFlag(name string, on bool) error {
	v := "no"
	if on {
		v = "yes"
	}
	_, err := h.db.Exec(`INSERT INTO preferences(name, value) VALUES(?, ?) ON CONFLICT(name) DO UPDATE SET value = excluded.value`, name, v)
	return err
}

func (h *History) load(session string) (items []*Item, saved bool, err error) {
	if err := h.db.QueryRow(`SELECT COUNT(1) > 0 FROM saved_sessions WHERE session_id = ?`, session).Scan(&saved); err != nil || !saved {
		return nil, false, err
	}
	rows, err := h.db.Query(`SELECT item_json FROM items WHERE session_id = ? ORDER BY seq`, session)
	if err != nil {
		return nil, saved, err
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		var it Item
		if err := rows.Scan(&b); err != nil {
			return items, saved, err
		}
		if err := json.Unmarshal(b, &it); err != nil {
			return items, saved, err
		}
		items = append(items, &it)
	}
	return items, saved, rows.Err()
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func (h *History) put(session string, it *Item) error { return put(h.db, session, it) }

func put(db execer, session string, it *Item) error {
	b, err := json.Marshal(redacted(*it))
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO items(session_id, item_id, item_json) VALUES(?, ?, ?)
		ON CONFLICT(session_id, item_id) DO UPDATE SET item_json = excluded.item_json`, session, it.ID, string(b))
	return err
}

// redacted removes recognisable secrets. This is best effort: anything else is stored as written.
func redacted(it Item) Item {
	it.Text = redact.String(it.Text)
	if it.Tool != nil {
		t := *it.Tool
		t.Input, t.Output = redact.String(t.Input), redact.String(t.Output)
		t.Files = append([]File(nil), t.Files...)
		for i := range t.Files {
			t.Files[i].Diff = redact.String(t.Files[i].Diff)
		}
		it.Tool = &t
	}
	return it
}

func (h *History) setSaved(ctx context.Context, session string, save bool, items []*Item) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if !save {
		if _, err := tx.Exec(`DELETE FROM saved_sessions WHERE session_id = ?`, session); err != nil {
			return err
		}
		return tx.Commit()
	}
	if _, err := tx.Exec(`INSERT INTO saved_sessions(session_id, since_utc) VALUES(?, ?)`, session, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	for _, it := range items {
		if err := put(tx, session, it); err != nil {
			return err
		}
	}
	return tx.Commit()
}
