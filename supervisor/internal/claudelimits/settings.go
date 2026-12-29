package claudelimits

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Install says where everything is. All paths are absolute.
type Install struct {
	Settings string // Claude Code's settings.json of the user
	Program  string // agctl, or its Windows helper
	Limits   string // where readings are stored
	Record   string // where the change is remembered, for the undo
	Flag     string // what the user adds to the commands to mean this place
	Shell    bool   // Claude Code runs the command with a POSIX shell; on Windows only if it finds Git Bash
}

// change is what was done to the settings. It is kept until the undo.
type change struct {
	Settings string `json:"settings"`
	Command  string `json:"command"`            // ours
	Original string `json:"original,omitempty"` // the user's command as it stood in the file, a JSON string
	Added    bool   `json:"added,omitempty"`    // there was no status line
	Inserted string `json:"inserted,omitempty"` // the bytes added then
	Created  bool   `json:"created,omitempty"`  // there was no settings file
}

// Plan is a change that has been worked out but not made.
type Plan struct {
	Settings      string
	Before, After string // the status line setting; Before is empty if there is none
	old, new      []byte
	existed       bool
	c             change
}

var (
	// ErrOn means that there is nothing to do.
	ErrOn = errors.New("the status line already reports limits to agctl")
	// ErrOff means that there is nothing to undo.
	ErrOff = errors.New("agctl has not changed this status line")
)

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// command builds the setting. If agctl is removed or cannot run, the user's own status line still gets its
// complete input. That status line is the last part of the pipe, in the same shell as before, so its output,
// errors and result are what Claude Code sees.
func (in Install) command(original string) (string, error) {
	if !in.Shell {
		return "", errors.New("Claude Code runs status lines with PowerShell here, which agctl does not support yet. With Git for Windows installed it uses Git Bash. Nothing was changed")
	}
	p, f := shQuote(filepath.ToSlash(in.Program)), shQuote(filepath.ToSlash(in.Limits))
	if original == "" {
		return "[ ! -x " + p + " ] || " + p + " statusline " + f, nil
	}
	return "{ [ -x " + p + " ] && " + p + " statusline -pass " + f + " || cat; } | {\n" + original + "\n}", nil
}

// member is one entry of a JSON object, by position.
type member struct{ key, start, end int }

// find locates a key at the top level of a JSON object. Everything else in the document stays as it is.
func find(doc []byte, name string) (m member, ok bool, err error) {
	if !json.Valid(doc) {
		return m, false, errors.New("the file is not valid JSON")
	}
	d := json.NewDecoder(bytes.NewReader(doc))
	if t, e := d.Token(); e != nil || t != json.Delim('{') {
		return m, false, errors.New("the file is not a JSON object")
	}
	for d.More() {
		before := int(d.InputOffset())
		t, e := d.Token()
		k, isKey := t.(string)
		if e != nil || !isKey {
			return m, false, errors.New("the file is not valid JSON")
		}
		var raw json.RawMessage
		if e := d.Decode(&raw); e != nil {
			return m, false, errors.New("the file is not valid JSON")
		}
		if k != name {
			continue
		}
		if ok {
			return m, false, fmt.Errorf("%q appears twice", name)
		}
		end := int(d.InputOffset())
		m, ok = member{key: before + bytes.IndexByte(doc[before:], '"'), start: end - len(raw), end: end}, true
	}
	if _, e := d.Token(); e != nil {
		return m, false, errors.New("the file is not valid JSON")
	}
	return m, ok, nil
}

// quoteJSON writes a string the way a person would, without \u0026 and the like.
func quoteJSON(s string) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

func splice(doc []byte, start, end int, with string) []byte {
	return append(append(append([]byte{}, doc[:start]...), with...), doc[end:]...)
}

func (in Install) read() (doc []byte, existed bool, err error) {
	doc, err = os.ReadFile(in.Settings)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return doc, err == nil, err
}

func (in Install) record() (c change, ok bool) {
	b, err := os.ReadFile(in.Record)
	return c, err == nil && json.Unmarshal(b, &c) == nil && c.Command != ""
}

// current returns the status line command in a document. have is false if there is no status line.
func current(doc []byte) (line, cmd member, text string, have bool, err error) {
	line, have, err = find(doc, "statusLine")
	if err != nil || !have {
		return
	}
	raw := doc[line.start:line.end]
	cmd, ok, err := find(raw, "command")
	if err != nil || !ok || json.Unmarshal(raw[cmd.start:cmd.end], &text) != nil {
		return line, cmd, "", true, errors.New("the status line setting has a form this version does not know")
	}
	return line, cmd, text, true, nil
}

// On works out how to add agctl to the status line.
func (in Install) On() (Plan, error) {
	doc, existed, err := in.read()
	if err != nil {
		return Plan{}, err
	}
	p := Plan{Settings: in.Settings, old: doc, existed: existed, c: change{Settings: in.Settings}}
	if !existed {
		cmd, err := in.command("")
		if err != nil {
			return p, err
		}
		p.After = `{ "type": "command", "command": ` + quoteJSON(cmd) + ` }`
		p.new = []byte("{\n  \"statusLine\": " + p.After + "\n}\n")
		p.c.Command, p.c.Added, p.c.Created = cmd, true, true
		return p, nil
	}
	line, cmd, text, have, err := current(doc)
	if err != nil {
		return p, fmt.Errorf("%s: %w", in.Settings, err)
	}
	if have {
		if c, ok := in.record(); ok && c.Command == text || strings.Contains(text, " statusline -pass ") || strings.Contains(text, " statusline '") {
			return p, ErrOn
		}
		p.Before = string(doc[line.start:line.end])
		if p.c.Command, err = in.command(text); err != nil {
			return p, err
		}
		p.c.Original = string(doc[line.start+cmd.start : line.start+cmd.end])
		p.new = splice(doc, line.start+cmd.start, line.start+cmd.end, quoteJSON(p.c.Command))
	} else {
		if p.c.Command, err = in.command(""); err != nil {
			return p, err
		}
		open := bytes.IndexByte(doc, '{') + 1
		rest := bytes.TrimLeft(doc[open:], " \t\r\n")
		space := string(doc[open : len(doc)-len(rest)])
		p.c.Added = true
		p.c.Inserted = `"statusLine": { "type": "command", "command": ` + quoteJSON(p.c.Command) + ` }`
		if rest[0] == '}' {
			p.c.Inserted = "\n  " + p.c.Inserted + "\n"
		} else {
			p.c.Inserted = space + p.c.Inserted + ","
		}
		p.new = splice(doc, open, open, p.c.Inserted)
	}
	l, _, _, _, err := current(p.new)
	if err != nil {
		return p, err
	}
	p.After = string(p.new[l.start:l.end])
	return p, nil
}

// Off works out how to undo the change. It touches only what agctl wrote, and only if it is still as written.
func (in Install) Off() (Plan, error) {
	c, ok := in.record()
	if !ok {
		return Plan{}, ErrOff
	}
	in.Settings = c.Settings
	doc, existed, err := in.read()
	if err != nil {
		return Plan{}, err
	}
	p := Plan{Settings: c.Settings, old: doc, existed: existed}
	if !existed {
		return p, ErrOff
	}
	line, cmd, text, have, err := current(doc)
	switch {
	case err != nil:
		return p, fmt.Errorf("%s: %w; nothing was changed", c.Settings, err)
	case !have:
		return p, ErrOff
	case text != c.Command:
		if !strings.Contains(text, filepath.ToSlash(in.Limits)) {
			return p, ErrOff // the user has a status line of their own again
		}
		return p, fmt.Errorf("the status line in %s was edited after agctl changed it, so agctl leaves it alone. Take out the part that names agctl by hand", c.Settings)
	}
	p.Before = string(doc[line.start:line.end])
	switch {
	case !c.Added:
		p.new = splice(doc, line.start+cmd.start, line.start+cmd.end, c.Original)
		l, _, _, _, err := current(p.new)
		if err != nil {
			return p, err
		}
		p.After = string(p.new[l.start:l.end])
	case !onlyOurs(doc[line.start:line.end]):
		return p, fmt.Errorf("someone added more settings to the status line in %s, so agctl leaves it alone. Remove \"statusLine\" by hand if you do not need them", c.Settings)
	case c.Inserted != "" && bytes.HasPrefix(doc[bytes.IndexByte(doc, '{')+1:], []byte(c.Inserted)):
		at := bytes.IndexByte(doc, '{') + 1
		p.new = splice(doc, at, at+len(c.Inserted), "")
	default: // another program has written the file again, in its own layout
		p.new = cut(doc, line)
	}
	if v := map[string]any{}; json.Unmarshal(p.new, &v) != nil {
		return p, errors.New("the result would not be valid JSON; nothing was changed")
	} else if c.Created && len(v) == 0 {
		p.new = nil
	}
	return p, nil
}

func onlyOurs(line []byte) bool {
	v := map[string]any{}
	return json.Unmarshal(line, &v) == nil && len(v) == 2 && v["type"] == "command"
}

// cut removes one member with the comma that belongs to it.
func cut(doc []byte, m member) []byte {
	after := bytes.TrimLeft(doc[m.end:], " \t\r\n")
	if after[0] == ',' {
		rest := bytes.TrimLeft(after[1:], " \t\r\n")
		return splice(doc, m.key, len(doc)-len(rest), "")
	}
	before := bytes.TrimRight(doc[:m.key], " \t\r\n")
	if before[len(before)-1] == ',' {
		return splice(doc, len(before)-1, m.end, "")
	}
	return splice(doc, len(before), len(doc)-len(after), "")
}

// Apply makes a planned change, unless the file is no longer what the plan was made for.
func (in Install) Apply(p Plan) error {
	path := p.Settings
	if r, err := filepath.EvalSymlinks(path); err == nil {
		path = r // a settings file kept elsewhere stays there
	}
	now, err := os.ReadFile(path)
	if exists := err == nil; exists != p.existed || !bytes.Equal(now, p.old) {
		return errors.New("the settings changed in the meantime; nothing was changed, please try again")
	}
	if p.c.Command != "" { // first, so that a change can always be undone
		b, err := json.MarshalIndent(p.c, "", "  ")
		if err != nil {
			return err
		}
		if err := errors.Join(os.MkdirAll(filepath.Dir(in.Record), 0o700), os.MkdirAll(filepath.Dir(path), 0o700)); err != nil {
			return err
		}
		if err := replaceFile(in.Record, append(b, '\n'), 0o600); err != nil {
			return err
		}
	}
	if p.new == nil {
		err = os.Remove(path)
	} else {
		mode := fs.FileMode(0o600)
		if fi, e := os.Stat(path); e == nil {
			mode = fi.Mode().Perm()
		}
		err = replaceFile(path, p.new, mode)
	}
	if err == nil && p.c.Command == "" {
		err = os.Remove(in.Record)
	}
	return err
}

// IsOn reports whether the status line in the settings is the one agctl wrote.
func (in Install) IsOn() bool {
	c, ok := in.record()
	if !ok {
		return false
	}
	in.Settings = c.Settings
	doc, existed, err := in.read()
	if err != nil || !existed {
		return false
	}
	_, _, text, _, err := current(doc)
	return err == nil && text == c.Command
}
