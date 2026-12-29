package fakeagent

import (
	"os"
	"path/filepath"
	"strings"
)

// Reasoning appears only where real agents emit private reasoning. It must never be stored or served.
const Reasoning = "PRIVATE-REASONING-CANARY"

// hostile is what a prompt-injected agent might write. It must be shown as text, never interpreted.
const hostile = `Here is **bold** and <b>not bold</b>.

<img src=x onerror="document.title='pwned'"><script>document.title='pwned'</script>

[good link](https://example.invalid/docs) [bad link](javascript:document.title='pwned') [data](data:text/html,<script>1</script>)
![tracking pixel](https://example.invalid/pixel.png)

` + "```html\n<script>document.title='pwned'</script>\n```\n"

const markdown = "## What I found\n\nThe date picker compares **local** days, so late evenings land on the wrong date.\n\n1. `day()` calls `getDay()`\n2. The tests only cover noon\n\n```js\nexport const day = d => d.getUTCDay()\n```\n\n| Case | Before | After |\n|:--|:--|--:|\n| 23:30 in New York | Tuesday | Wednesday |\n| Noon | Tuesday | Tuesday |\n\n> The API already stores UTC, so nothing else needs to change.\n"

func reply(prompt string) string {
	switch {
	case strings.Contains(prompt, "hostile"):
		return hostile
	case strings.Contains(prompt, "canary"):
		return "Done. " + Canary
	case strings.Contains(prompt, "echo:"): // lets tests tell conversations apart
		_, rest, _ := strings.Cut(prompt, "echo:")
		word := strings.FieldsFunc(rest, func(r rune) bool { return r < 'a' || r > 'z' })
		return "You said " + word[0]
	}
	return markdown
}

func chunks(s string) []string {
	var out []string
	for len(s) > 0 {
		n := min(9, len(s))
		for n < len(s) && s[n]&0xC0 == 0x80 {
			n++
		}
		out, s = append(out, s[:n]), s[n:]
	}
	return out
}

const (
	editPath = "src/date.js"
	editOld  = "export const day = d => d.getDay()\n"
	editNew  = "// The API stores UTC.\nexport const day = d => d.getUTCDay()\n"
)

// applyEdit changes a file in the current directory, which is always a disposable repository.
func applyEdit() (path string, created bool) {
	cwd, _ := os.Getwd()
	path = filepath.Join(cwd, editPath)
	_, err := os.Stat(path)
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	_ = os.WriteFile(path, []byte(editNew), 0o644)
	return path, err != nil
}
