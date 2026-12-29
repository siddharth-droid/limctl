//go:build unix

package claudelimits

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary stands in for agctl.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "statusline" {
		switch os.Getenv("TAP_FAULT") {
		case "crash":
			os.Exit(7)
		case "slow disk":
			testRecordDelay = time.Minute
		}
		Tap(os.Args[2:], os.Stdin, os.Stdout)
		return
	}
	os.Exit(m.Run())
}

var now = time.Unix(1_800_000_000, 0)

func doc(five, fiveReset, seven, sevenReset any) []byte {
	b, _ := json.Marshal(map[string]any{"cwd": "/SECRET/path", "transcript_path": "/SECRET/transcript", "session_id": "SECRET-session", "rate_limits": map[string]any{
		"five_hour": map[string]any{"used_percentage": five, "resets_at": fiveReset}, "seven_day": map[string]any{"used_percentage": seven, "resets_at": sevenReset, "note": "SECRET"}, "spend_limit": map[string]any{"used_percentage": 1, "resets_at": 1}}})
	return b
}

func TestExtractLeavesOutWhatIsMissingOrWrong(t *testing.T) {
	in, week := now.Unix()+3600, now.Unix()+5*86400
	for name, c := range map[string]struct {
		doc  []byte
		want string
	}{
		"both":                    {doc(23.5, in, 41, week), "five_hour=23.5 seven_day=41"},
		"zero is a reading":       {doc(0, in, 0, week), "five_hour=0 seven_day=0"},
		"before the first answer": {[]byte(`{"session_id":"x"}`), ""},
		"null":                    {[]byte(`{"rate_limits":null}`), ""},
		"one missing":             {[]byte(fmt.Sprintf(`{"rate_limits":{"seven_day":{"used_percentage":9,"resets_at":%d}}}`, week)), "seven_day=9"},
		"no number":               {doc("12", in, nil, week), ""},
		"out of range":            {doc(-1, in, 100.1, week), ""},
		"no reset":                {doc(5, nil, 6, "soon"), ""},
		"already reset":           {doc(90, now.Unix()-1, 41, week), "seven_day=41"},
		"reset too far":           {doc(5, now.Unix()+7*3600, 6, now.Unix()+9*86400), ""},
		"milliseconds":            {doc(5, in*1000, 6, week), "seven_day=6"},
		"limits not object":       {[]byte(`{"rate_limits":[1,2]}`), ""},
		"window not object":       {[]byte(`{"rate_limits":{"five_hour":7}}`), ""},
		"not JSON":                {[]byte(`{"rate_limits":{"five_hour":`), ""},
		"empty":                   {nil, ""},
	} {
		got := Extract(c.doc, now).Limits
		var parts []string
		for _, n := range []string{"five_hour", "seven_day"} {
			if w, ok := got[n]; ok {
				parts = append(parts, fmt.Sprintf("%s=%v", n, w.Used))
			}
		}
		if s := strings.Join(parts, " "); s != c.want {
			t.Errorf("%s: %q, want %q", name, s, c.want)
		}
	}
}

// said is one run of the status line. Who is the session, and worked grows with every answer in it. Limits that
// are -1 are left out. Times are in seconds.
type said struct {
	at     int64
	who    string
	worked int
	five   float64
	week   float64
	want   string // what is stored then: 5-hour and weekly, and the second each was received; ? is uncertain
}

const usual = 9000 // the 5-hour limit resets then; the weekly one much later

// The reports that were seen with the real Claude Code, and what else can happen.
var stories = map[string][]said{
	"an idle session redraws after a newer answer elsewhere": {
		{0, "A", 1, 20, 40, "20@0 40@0"}, {60, "B", 1, 35, 42, "35@60 42@60"}, {70, "A", 1, 20, 40, "35@60 42@60"}, {7000, "A", 1, 20, 40, "35@60 42@60"}},
	"two busy sessions, one answer overtakes the other": {
		{0, "A", 1, 20, 40, "20@0 40@0"}, {5, "B", 1, 22, 40, "22@5 40@5"}, {10, "A", 2, 24, 41, "24@10 41@10"}, {11, "B", 2, 23, 41, "24@10 41@10"}, {20, "B", 3, 26, 41, "26@20 41@20"}},
	"a busy session is well behind another, but growing": {
		{0, "A", 1, 20, 40, "20@0 40@0"}, {5, "B", 1, 30, 40, "30@5 40@5"}, {6, "A", 2, 23, 40, "30@5 40@5"}},
	"an idle session is cleared and goes on under a new identifier": {
		{0, "A", 1, 20, 40, "20@0 40@0"}, {60, "B", 1, 35, 42, "35@60 42@60"}, {70, "A2", 0, 20, 40, "35@60 42@60"}},
	"a slow run of the status line is recorded late": {
		{0, "A", 1, 20, 40, "20@0 40@0"}, {10, "A", 3, 24, 41, "24@10 41@10"}, {11, "A", 2, 22, 41, "24@10 41@10"}},
	"the same numbers after a new answer are confirmed": {
		{0, "A", 1, 20, 40, "20@0 40@0"}, {300, "A", 1, 20, 40, "20@0 40@0"}, {400, "A", 2, 20, 40, "20@400 40@400"}},
	"the 5-hour limit resets, and idle sessions report the weekly one alone": {
		{0, "A", 1, 20, 40, "20@0 40@0"}, {60, "B", 1, 35, 42, "35@60 42@60"}, {usual + 1, "A", 1, -1, 40, "35@60 42@60"}, {usual + 2, "B", 1, -1, 42, "35@60 42@60"}},

	"lowered early, the same session goes on": {
		{0, "A", 1, 35, 42, "35@0 42@0"}, {100, "A", 2, 2, 42, "2@100 42@100"}, {110, "A", 2, 2, 42, "2@100 42@100"}, {200, "A", 3, 4, 42, "4@200 42@200"}},
	"lowered early, and an idle session repeats the old number": {
		{0, "A", 1, 35, 42, "35@0 42@0"}, {5, "B", 1, 36, 42, "36@5 42@5"}, {100, "A", 2, 2, 42, "2@100 42@5"}, {110, "B", 1, 36, 42, "2@100 42@5"},
		{120, "B", 1, 36, 42, "2@100 42@5"}, {300, "B", 2, 5, 42, "5@300 42@300"}},
	"lowered early, a session that began later": {
		{0, "A", 1, 35, 42, "35@0 42@0"}, {100, "C", 0, -1, -1, "35@0 42@0"}, {110, "C", 1, 2, 42, "2@110 42@110"}, {120, "A", 1, 35, 42, "2@110 42@110"}},
	"lowered early, a session goes on after /clear": {
		{0, "A", 1, 35, 42, "35@0 42@0"}, {100, "A2", 0, 35, 42, "35@0 42@0"}, {110, "A2", 1, 2, 42, "2@110 42@110"}},
	"lowered early, an old session is resumed": {
		{0, "A", 1, 20, 40, "20@0 40@0"}, {50, "B", 1, 35, 42, "35@50 42@50"}, {100, "A", 1, -1, -1, "35@50 42@50"}, {110, "A", 2, 4, 42, "4@110 42@110"}},
	"lowered early to a number that was seen before": {
		{0, "A", 1, 20, 42, "20@0 42@0"}, {50, "B", 1, 35, 42, "35@50 42@50"}, {60, "B", 1, 35, 42, "35@50 42@50"}, {100, "B", 2, 20, 42, "20@100 42@100"}},
	"only the weekly limit is lowered": {
		{0, "A", 1, 35, 90, "35@0 90@0"}, {100, "B", 0, -1, -1, "35@0 90@0"}, {110, "B", 1, 36, 1, "36@110 1@110"}},
	"the weekly limit is lowered, told by a session agctl has not met": {
		{0, "A", 1, 35, 90, "35@0 90@0"}, {110, "B", 5, 36, 1, "36@110 1@110"}},

	"a session agctl has not met reports a lower number: old or new?": {
		{0, "A", 1, 35, 42, "35@0 42@0"}, {100, "B", 7, 2, 42, "35?2@0 42@0"}, {110, "A", 1, 35, 42, "35?2@0 42@0"}, {200, "B", 8, 3, 42, "3@200 42@200"}},
	"the same, and the higher number is confirmed": {
		{0, "A", 1, 35, 42, "35@0 42@0"}, {100, "B", 7, 20, 40, "35?20@0 42?40@0"}, {200, "A", 2, 35, 42, "35@200 42@200"}},
	"the same, and use goes on": {
		{0, "A", 1, 35, 42, "35@0 42@0"}, {100, "B", 7, 20, 42, "35?20@0 42@0"}, {200, "A", 2, 36, 42, "36@200 42@200"}},
	"one point less from a session agctl has not met is not worth a doubt": {
		{0, "A", 1, 35, 42, "35@0 42@0"}, {1, "B", 7, 34, 42, "35@0 42@0"}},
	"an old report has a limit the store lacks": {
		{0, "A", 1, -1, 60, "- 60@0"}, {10, "B", 7, 7, 50, "7@10 60?50@0"}},
}

func (r said) document() []byte { return r.with(usual, 300000) }

func (r said) with(fiveReset, weekReset int64) []byte {
	limits := map[string]any{}
	if r.five >= 0 {
		limits["five_hour"] = map[string]any{"used_percentage": r.five, "resets_at": now.Unix() + fiveReset}
	}
	if r.week >= 0 {
		limits["seven_day"] = map[string]any{"used_percentage": r.week, "resets_at": now.Unix() + weekReset}
	}
	d := map[string]any{"session_id": "SECRET-" + r.who, "cwd": "/SECRET", "cost": map[string]any{"total_api_duration_ms": r.worked * 1000}}
	if len(limits) > 0 {
		d["rate_limits"] = limits
	}
	b, _ := json.Marshal(d)
	return b
}

func shown(r Reading) string {
	var out []string
	for _, n := range []string{"five_hour", "seven_day"} {
		w, ok := r.Limits[n]
		if !ok {
			out = append(out, "-")
			continue
		}
		doubt := ""
		if w.Lower != nil {
			doubt = fmt.Sprintf("?%v", *w.Lower)
		}
		out = append(out, fmt.Sprintf("%v%s@%d", w.Used, doubt, w.ReceivedAt/1000-now.Unix()))
	}
	return strings.Join(out, " ")
}

func TestConflictingReports(t *testing.T) {
	for name, story := range stories {
		path := t.TempDir() + "/l.json"
		for i, s := range story {
			if err := record(path, s.document(), now.Add(time.Duration(s.at)*time.Second)); err != nil {
				t.Fatal(err)
			}
			r, err := Load(path)
			if got := shown(r); err != nil || got != s.want || r.JumpedAt > 0 {
				t.Errorf("%s, report %d: %s, jumped %v; want %s", name, i+1, got, r.JumpedAt > 0, s.want)
			}
		}
		if b, _ := os.ReadFile(path); strings.Contains(string(b), "SECRET") {
			t.Errorf("%s: an identifier was stored: %s", name, b)
		}
	}
}

// Reset times that change while a window still runs: another account, or the provider.
func TestResetTimesThatDoNotFit(t *testing.T) {
	type step struct {
		said
		five, week int64
		jump       bool
	}
	for name, story := range map[string][]step{
		"another account, and a session of the first one goes on redrawing": {
			{said{0, "A", 1, 80, 90, "80@0 90@0"}, 9000, 300000, false}, {said{50, "B", 0, -1, -1, "80@0 90@0"}, 0, 0, false}, {said{100, "B", 1, 5, 10, "5@100 10@100"}, 12000, 500000, true},
			{said{110, "A", 1, 80, 90, "5@100 10@100"}, 9000, 300000, true}, {said{120, "B", 2, 6, 10, "6@120 10@120"}, 12000, 500000, true}, {said{9001, "A", 1, -1, 90, "6@120 10@120"}, 9000, 300000, true}},
		"another account whose limits reset partly later and partly earlier": {
			{said{0, "A", 1, 80, 90, "80@0 90@0"}, 9000, 300000, false}, {said{50, "B", 0, -1, -1, "80@0 90@0"}, 0, 0, false}, {said{100, "B", 1, 5, 10, "5@100 10@100"}, 12000, 100000, true}, {said{110, "A", 1, 80, 90, "5@100 10@100"}, 9000, 300000, true}},
		"another account whose limits reset earlier": {
			{said{0, "A", 1, 80, 90, "80@0 90@0"}, 9000, 300000, false}, {said{50, "B", 0, -1, -1, "80@0 90@0"}, 0, 0, false}, {said{100, "B", 1, 5, 10, "5@100 10@100"}, 4000, 100000, true}, {said{110, "A", 1, 80, 90, "5@100 10@100"}, 9000, 300000, true}},
		"another account with only a weekly limit so far": {
			{said{0, "A", 1, 80, 90, "80@0 90@0"}, 9000, 300000, false}, {said{50, "B", 0, -1, -1, "80@0 90@0"}, 0, 0, false}, {said{100, "B", 1, -1, 10, "- 10@100"}, 0, 100000, true}},
		"an early reset that starts a new window": {
			{said{0, "A", 1, 80, 90, "80@0 90@0"}, 9000, 300000, false}, {said{100, "A", 2, 1, 90, "1@100 90@100"}, 17000, 300000, true}, {said{110, "B", 1, 80, 90, "1@100 90@100"}, 9000, 300000, true}},
		"a session agctl has not met reports other reset times: only its next answer counts": {
			{said{0, "A", 1, 80, 90, "80@0 90@0"}, 9000, 300000, false}, {said{100, "B", 7, 5, 10, "80@0 90@0"}, 12000, 500000, true}, {said{200, "B", 8, 6, 10, "6@200 10@200"}, 12000, 500000, true}},
		"the user signs in to another account in the same session": {
			{said{0, "A", 1, 80, 90, "80@0 90@0"}, 9000, 300000, false}, {said{5, "B", 1, 81, 90, "81@5 90@5"}, 9000, 300000, false}, {said{100, "A", 2, 5, 10, "5@100 10@100"}, 12000, 500000, true}},
		"a new window begins a little before the old one ends here": {
			{said{0, "A", 1, 90, 40, "90@0 40@0"}, 9000, 300000, false}, {said{8960, "A", 2, 1, 40, "1@8960 40@8960"}, 27000, 300000, false}},
		"reset times differ by seconds": {
			{said{0, "A", 1, 20, 40, "20@0 40@0"}, 9000, 300000, false}, {said{60, "A", 2, 25, 40, "25@60 40@60"}, 9004, 299990, false}},
	} {
		var r Reading
		for i, s := range story {
			at := now.Add(time.Duration(s.at) * time.Second)
			r.Take(Extract(s.with(s.five, s.week), at), at)
			if got := shown(r); got != s.want || (r.JumpedAt > 0) != s.jump {
				t.Errorf("%s, report %d: %s, jumped %v; want %s, %v", name, i+1, got, r.JumpedAt > 0, s.want, s.jump)
			}
		}
	}
}

// Many sessions at random, each seeing the true use at the moment of its answers, repeating itself in between,
// with one early reset. Whatever is shown as certain must never be older than what was shown before.
func TestRandomSessionsNeverGoBack(t *testing.T) {
	rnd := rand.New(rand.NewSource(5))
	for round := range 400 {
		type session struct {
			worked   int
			use      float64
			measured int
		}
		all := map[string]*session{}
		var r Reading
		use, lowered, shownAge := 5.0, rnd.Intn(80)+20, 0
		when := map[float64]int{} // when each use was last true
		for step := range 160 {
			at := now.Add(time.Duration(step*2) * time.Second)
			if step == lowered {
				use = 0.25 // fractions tell the numbers after the reset from those before
			}
			who := string(rune('A' + rnd.Intn(5)))
			s := all[who]
			switch {
			case s == nil:
				all[who] = &session{use: -1}
				s = all[who]
			case rnd.Intn(3) == 0:
				use++
				s.worked++
				s.use, s.measured = use, step
			}
			when[use] = step
			r.Take(Extract(said{0, who, s.worked, s.use, 40, ""}.document(), at), at)
			w, ok := r.Limits["five_hour"]
			if !ok || w.Lower != nil {
				continue
			}
			if when[w.Used] < shownAge {
				t.Fatalf("round %d, step %d: went back from a number of step %d to one of %d", round, step, shownAge, when[w.Used])
			}
			shownAge = when[w.Used]
			if s.measured == step && s.worked > 0 && w.Used != use {
				t.Fatalf("round %d, step %d: a new answer said %v, shown %v", round, step, use, w.Used)
			}
		}
	}
}

func TestMemoryOfSessionsIsBounded(t *testing.T) {
	var r Reading
	for i := range 2 * maxSessions {
		at := now.Add(time.Duration(i) * time.Second)
		r.Take(Extract(said{0, fmt.Sprint(i), 1, 5, 5, ""}.document(), at), at)
	}
	if len(r.Sessions) != maxSessions {
		t.Errorf("%d sessions are remembered", len(r.Sessions))
	}
	later := now.Add(forgetAfter + time.Hour)
	r.Take(Extract([]byte(`{"session_id":"x"}`), later), later)
	if len(r.Sessions) != 1 {
		t.Errorf("%d sessions after a week", len(r.Sessions))
	}
}

func TestClearForgetsEverythingOfItsOwn(t *testing.T) {
	in := newInstall(t)
	in.write(t, `{"model":"opus"}`)
	do(t, in, in.On)
	settings := in.text()
	first := said{0, "A", 1, 20, 40, ""}.document()
	_ = record(in.Limits, first, now)
	old, _ := Load(in.Limits)
	var out bytes.Buffer
	if err := CLI([]string{"clear"}, in, "Here", nil, &out); err != nil || !strings.Contains(out.String(), "switched accounts") {
		t.Fatalf("%v %s", err, &out)
	}
	r, err := Load(in.Limits)
	if err != nil || len(r.Limits) != 0 || len(r.Sessions) != 0 || r.Salt != "" || r.ClearedAt == 0 || in.text() != settings || !in.IsOn() {
		t.Errorf("%+v %v, settings %s", r, err, in.text())
	}
	_ = record(in.Limits, first, now) // the next report is welcome again
	if r, _ = Load(in.Limits); len(r.Limits) != 2 || r.ClearedAt == 0 || r.Salt == old.Salt {
		t.Errorf("after clearing: %+v", r)
	}
}

func TestStoreOfTheFirstAlphaIsTakenOver(t *testing.T) {
	path := t.TempDir() + "/l.json"
	w := func(five, week float64) string {
		return fmt.Sprintf(`{"five_hour":{"used_percent":%v,"resets_at":%d,"received_at":%d},"seven_day":{"used_percent":%v,"resets_at":%d,"received_at":%d}}`, five, now.Unix()+usual, now.UnixMilli(), week, now.Unix()+300000, now.UnixMilli())
	}
	_ = os.WriteFile(path, []byte(`{"version":2,"limits":`+w(35, 42)+`,"recent":[`+w(20, 40)+`,`+w(35, 42)+`]}`), 0o600)
	if err := record(path, said{0, "A", 1, 20, 40, ""}.document(), now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if r, err := Load(path); err != nil || shown(r) != "35@0 42@0" {
		t.Errorf("%s %v", shown(r), err)
	}
}

func TestMessagesNameThePlace(t *testing.T) {
	for _, flag := range []string{"", " --windows"} {
		in := newInstall(t)
		in.Flag = flag
		var on, off bytes.Buffer
		_ = CLI([]string{"on", "--yes"}, in, "x", nil, &on)
		_ = CLI([]string{"off", "--yes"}, in, "x", nil, &off)
		_ = CLI(nil, in, "x", nil, &off)
		if !strings.HasSuffix(on.String(), "Undo: agctl claude-limits off"+flag+"\n") || !strings.Contains(off.String(), "agctl claude-limits on"+flag+"\n") {
			t.Errorf("%q: %s%s", flag, &on, &off)
		}
	}
}

func newInstall(t *testing.T) Install {
	d := t.TempDir()
	return Install{Settings: d + "/claude/settings.json", Program: d + "/it's agctl/agctl", Limits: d + "/state dir/claude-limits.json", Record: d + "/config/status-line.json", Shell: true}
}

func (in Install) write(t *testing.T, s string) {
	t.Helper()
	_ = os.MkdirAll(filepath.Dir(in.Settings), 0o755)
	if err := os.WriteFile(in.Settings, []byte(s), 0o640); err != nil {
		t.Fatal(err)
	}
}

func do(t *testing.T, in Install, f func() (Plan, error)) {
	t.Helper()
	p, err := f()
	if err == nil {
		err = in.Apply(p)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func (in Install) text() string { b, _ := os.ReadFile(in.Settings); return string(b) }

const mine = `"statusLine" : {"padding":2, "type":"command","command" : "~/my \"line\".sh \u0026\u0026 echo é","refreshInterval":5}`

func TestUndoGivesBackTheSameBytes(t *testing.T) {
	for name, s := range map[string]string{
		"one line": `{"model":"opus"}`, "empty": `{}`, "empty with space": "{ \n }\n", "indented": "{\n  \"model\": \"opus\",\n  \"env\": {\"statusLine\": \"no\"}\n}\n", "tabs and CRLF": "{\r\n\t\"a\": [1, 2],\r\n\t\"b\": null\r\n}\r\n",
		"own": "{" + mine + "}", "own first": "{\n    " + mine + ",\n    \"model\":\"opus\"\n}", "own last": "{ \"x\": 1.0, " + mine + " }\n\n", "no file": "",
	} {
		t.Run(name, func(t *testing.T) {
			in := newInstall(t)
			if s != "" {
				in.write(t, s)
			}
			do(t, in, in.On)
			if !in.IsOn() || !json.Valid([]byte(in.text())) {
				t.Fatalf("on: %s", in.text())
			}
			if strings.Contains(s, "padding") && !strings.Contains(in.text(), `"padding":2`) {
				t.Errorf("other settings of the status line changed: %s", in.text())
			}
			if _, err := in.On(); !errors.Is(err, ErrOn) {
				t.Errorf("twice: %v", err)
			}
			do(t, in, in.Off)
			if in.text() != s || in.IsOn() {
				t.Errorf("undo left %q, want %q", in.text(), s)
			}
			if _, err := os.Stat(in.Settings); (err == nil) != (s != "") {
				t.Errorf("file exists: %v", err == nil)
			}
			if fi, err := os.Stat(in.Settings); err == nil && fi.Mode().Perm() != 0o640 {
				t.Errorf("mode %v", fi.Mode())
			}
			if _, err := in.Off(); !errors.Is(err, ErrOff) {
				t.Errorf("off twice: %v", err)
			}
		})
	}
}

func TestUndoKeepsLaterEdits(t *testing.T) {
	compact := func(s string) string {
		var v any
		_ = json.Unmarshal([]byte(s), &v)
		b, _ := json.Marshal(v)
		return string(b)
	}
	rewrite := func(s string) string {
		var v map[string]any
		_ = json.Unmarshal([]byte(s), &v)
		v["new"] = true
		b, _ := json.MarshalIndent(v, "", "    ")
		return string(b)
	}
	for _, start := range []string{"", `{}`, `{"model":"opus"}`, "{" + mine + ",\"model\":\"opus\"}"} {
		in := newInstall(t)
		if start != "" {
			in.write(t, start)
		}
		do(t, in, in.On)
		in.write(t, rewrite(in.text())) // another program adds a setting, and lays the file out anew
		do(t, in, in.Off)
		want := `{"new":true}`
		if start != "" && start != "{}" {
			want = compact(strings.TrimSuffix(start, "}") + `,"new":true}`)
		}
		if got := compact(in.text()); got != want {
			t.Errorf("%q: %s, want %s", start, got, want)
		}
	}
}

func TestUndoLeavesAnEditedStatusLineAlone(t *testing.T) {
	for name, c := range map[string]struct {
		start string
		edit  func(string) string
		want  error // nil: refused with an explanation
	}{
		"command edited":  {"{" + mine + "}", func(s string) string { return strings.Replace(s, "echo é", "echo changed", 1) }, nil},
		"field added":     {`{}`, func(s string) string { return strings.Replace(s, `"type"`, `"padding": 1, "type"`, 1) }, nil},
		"replaced":        {"{" + mine + "}", func(string) string { return `{"statusLine":{"type":"command","command":"new"}}` }, ErrOff},
		"removed":         {"{" + mine + "}", func(string) string { return `{}` }, ErrOff},
		"no longer JSON":  {`{}`, func(s string) string { return s + "}" + "{" }, nil},
		"odd status line": {`{}`, func(string) string { return `{"statusLine":7}` }, nil},
	} {
		in := newInstall(t)
		in.write(t, c.start)
		do(t, in, in.On)
		in.write(t, c.edit(in.text()))
		before := in.text()
		_, err := in.Off()
		if name == "no longer JSON" { // what follows a complete object is not looked at by the locator, but it must not be lost either
			if err == nil {
				t.Errorf("%s: accepted", name)
			}
			continue
		}
		if err == nil || (c.want != nil) != errors.Is(err, ErrOff) || in.text() != before {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestOnRefusesWhatItDoesNotUnderstand(t *testing.T) {
	for _, s := range []string{`[]`, `{"a":1,}`, `{"statusLine":{"type":"command"}}`, `{"statusLine":"x"}`, `{` + mine + `,` + mine + `}`, `not json`, `{"a":1} x`, "\ufeff{}"} {
		in := newInstall(t)
		in.write(t, s)
		if _, err := in.On(); err == nil {
			t.Errorf("%s was accepted", s)
		}
	}
	in := newInstall(t)
	in.Shell = false
	if _, err := in.On(); err == nil {
		t.Error("PowerShell was accepted")
	}
	// The file changes between the question and the answer.
	in = newInstall(t)
	in.write(t, `{}`)
	p, _ := in.On()
	in.write(t, `{"a":1}`)
	if err := in.Apply(p); err == nil || in.text() != `{"a":1}` {
		t.Errorf("%v %s", err, in.text())
	}
}

func TestLinkedSettingsStayLinked(t *testing.T) {
	in := newInstall(t)
	real := filepath.Dir(in.Record) + "-dotfiles.json"
	_ = os.MkdirAll(filepath.Dir(in.Settings), 0o755)
	_ = os.WriteFile(real, []byte(`{}`), 0o600)
	_ = os.Symlink(real, in.Settings)
	do(t, in, in.On)
	do(t, in, in.Off)
	if l, err := os.Readlink(in.Settings); err != nil || l != real || in.text() != `{}` {
		t.Errorf("%s %v %s", l, err, in.text())
	}
}

// install puts the stand-in for agctl in place.
func (in Install) install(t *testing.T) {
	self, _ := os.Executable()
	_ = os.MkdirAll(filepath.Dir(in.Program), 0o755)
	if err := os.Symlink(self, in.Program); err != nil {
		t.Fatal(err)
	}
}

// run runs a status line command as Claude Code does, and returns everything Claude Code can see.
func run(t *testing.T, command string, stdin []byte, env ...string) (seen string, took time.Duration) {
	t.Helper()
	c := exec.Command("/bin/sh", "-c", command)
	c.Stdin, c.Env = bytes.NewReader(stdin), append(append(os.Environ(), "COLUMNS=77"), env...)
	var out, errs bytes.Buffer
	c.Stdout, c.Stderr = &out, &errs
	began := time.Now()
	_ = c.Run()
	return fmt.Sprintf("out %q err %q exit %d", out.String(), errs.String(), c.ProcessState.ExitCode()), time.Since(began)
}

// A status line of the user's must not be able to tell that agctl is there, or that it is not.
func TestOwnStatusLineBehavesTheSame(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	noise := make([]byte, 300_000)
	for i := range noise {
		noise[i] = byte(r.Intn(256))
	}
	soon := time.Now().Unix() + 3600
	inputs := map[string][]byte{"limits": doc(23.5, soon, 41, soon), "no newline": []byte("x"), "empty": nil, "bytes": noise, "too long": bytes.Repeat([]byte("y"), maxInput+5)}
	for name, own := range map[string]string{
		"hash": "cksum", "fails": "cat >/dev/null; echo partly; echo oops >&2; exit 3", "does not read": "echo hello",
		"variables": `x=$(wc -c); printf '%s %s %s' "$x" "$COLUMNS" "$0"`, "ends in a comment": "wc -c # count", "lines": "read -r a\necho \"${#a}\"\nif true; then\n echo it\\'s\nfi",
		"pipe": "cksum | tr 0-9 a-j; false", "background": "cksum & wait", "quotes": `echo 'a' "b" \$HOME é`,
	} {
		for state, env := range map[string]string{"installed": "", "removed": "", "crash": "TAP_FAULT=crash", "slow disk": "TAP_FAULT=slow disk"} {
			t.Run(name+"/"+state, func(t *testing.T) {
				t.Parallel()
				in := newInstall(t)
				b, _ := json.Marshal(own)
				in.write(t, `{"statusLine":{"type":"command","command":`+string(b)+`}}`)
				do(t, in, in.On)
				if state != "removed" {
					in.install(t)
				}
				d, _ := os.ReadFile(in.Settings)
				_, _, command, _, _ := current(d)
				for kind, stdin := range inputs {
					want, alone := run(t, own, stdin)
					got, took := run(t, command, stdin, env)
					if got != want || took > alone+5*time.Second {
						t.Errorf("%s, after %v instead of %v:\n got %.300s\nwant %.300s", kind, took, alone, got, want)
					}
				}
				if _, err := Load(in.Limits); state == "installed" && err != nil {
					t.Errorf("nothing was recorded: %v", err)
				}
			})
		}
	}
}

func TestWithoutAnOwnStatusLineNothingIsShown(t *testing.T) {
	soon := time.Now().Unix() + 3600
	for _, installed := range []bool{true, false} {
		in := newInstall(t)
		do(t, in, in.On)
		if installed {
			in.install(t)
		}
		d, _ := os.ReadFile(in.Settings)
		_, _, command, _, _ := current(d)
		if got, _ := run(t, command, doc(23.5, soon, 41, soon)); got != `out "" err "" exit 0` {
			t.Errorf("installed %v: %s", installed, got)
		}
		b, err := os.ReadFile(in.Limits)
		if installed && (err != nil || strings.Contains(string(b), "SECRET") || strings.Contains(string(b), "spend")) {
			t.Errorf("stored: %s %v", b, err)
		}
		if installed {
			fi, _ := os.Stat(in.Limits)
			if fi.Mode().Perm() != 0o600 {
				t.Errorf("mode %v", fi.Mode())
			}
			var r map[string]any
			_ = json.Unmarshal(b, &r)
			for k := range r {
				if k != "version" && k != "limits" && k != "sessions" && k != "salt" {
					t.Errorf("stored %s", k)
				}
			}
			for _, x := range r["sessions"].(map[string]any) {
				if len(x.(map[string]any)) != 3 {
					t.Errorf("stored of a session: %v", x)
				}
			}
			for _, w := range r["limits"].(map[string]any) {
				if len(w.(map[string]any)) != 3 {
					t.Errorf("stored more than three values: %v", w)
				}
			}
		}
	}
}

func TestManySessionsAtOnceLeaveAWholeFile(t *testing.T) {
	path := t.TempDir() + "/l.json"
	done := make(chan bool)
	soon := time.Now().Unix() + 3600
	for g := range 8 {
		go func() {
			for i := range 100 {
				_ = record(path, doc(float64(g*10+i%10), soon, float64(i), soon), time.Now())
				if _, err := Load(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Error(err)
				}
			}
			done <- true
		}()
	}
	for range 8 {
		<-done
	}
	if left, _ := filepath.Glob(filepath.Dir(path) + "/.agctl-*"); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestDamagedStoreIsNotShown(t *testing.T) {
	path := t.TempDir() + "/l.json"
	for s, n := range map[string]int{`{`: -1, `{"version":4}`: -1, `{"version":1,"limits":{"five_hour":{"used_percent":5,"resets_at":1}}}`: 0, `{"version":3,"limits":{"five_hour":{"used_percent":500,"resets_at":1,"received_at":1},"other":{"used_percent":5,"resets_at":1,"received_at":1},"seven_day":{"used_percent":5,"resets_at":1,"received_at":1}}}`: 1} {
		_ = os.WriteFile(path, []byte(s), 0o600)
		r, err := Load(path)
		if n < 0 != (err != nil) || n >= 0 && len(r.Limits) != n {
			t.Errorf("%s: %v %v", s, r, err)
		}
	}
	// A damaged store is replaced by the next good reading.
	_ = os.WriteFile(path, []byte(`{`), 0o600)
	soon := time.Now().Unix() + 3600
	if err := record(path, doc(5, soon, 6, soon), time.Now()); err != nil {
		t.Fatal(err)
	}
	if r, err := Load(path); err != nil || len(r.Limits) != 2 {
		t.Errorf("%v %v", r, err)
	}
}

func TestCommandAsksFirst(t *testing.T) {
	in := newInstall(t)
	in.write(t, "{"+mine+"}")
	before := in.text()
	for _, c := range []struct {
		args    []string
		answer  string
		changed bool
	}{{[]string{"on", "--dry-run", "--yes"}, "", false}, {[]string{"on"}, "", false}, {[]string{"on"}, "y\n", false}, {[]string{"on"}, "yes\n", true}, {[]string{"off"}, "no\n", true}, {[]string{"off"}, "yes\n", false}, {[]string{}, "", false}} {
		var out bytes.Buffer
		if err := CLI(c.args, in, "Here", strings.NewReader(c.answer), &out); err != nil {
			t.Fatal(err)
		}
		if (in.text() != before) != c.changed {
			t.Errorf("%v %q: changed %v\n%s", c.args, c.answer, in.text() != before, &out)
		}
		if len(c.args) == 1 && c.args[0] == "on" && (!strings.Contains(out.String(), in.Settings) || !strings.Contains(out.String(), "+ {")) {
			t.Errorf("the change was not shown: %s", &out)
		}
	}
	if CLI([]string{"nonsense"}, in, "", nil, &bytes.Buffer{}) == nil {
		t.Error("nonsense was accepted")
	}
}

type closedPipe struct{}

func (closedPipe) Write([]byte) (int, error) { return 0, errors.New("nobody reads") }
func (closedPipe) Close() error              { return nil }

// A status line that does not read its input must not cost the reading.
func TestReadingSurvivesAStatusLineThatDoesNotRead(t *testing.T) {
	path := t.TempDir() + "/l.json"
	soon := time.Now().Unix() + 3600
	long := append(bytes.Repeat([]byte(" "), 300_000), doc(7, soon, 8, soon)...)
	Tap([]string{"-pass", path}, struct{ io.Reader }{bytes.NewReader(long)}, closedPipe{}) // in pieces, as from a pipe
	if r, err := Load(path); err != nil || r.Limits["five_hour"].Used != 7 {
		t.Errorf("%+v %v", r, err)
	}
}

// What another version or an accident left behind must never be lost, taken for a reading, or trouble Claude Code.
func TestFilesThatCannotBeRead(t *testing.T) {
	report := func(path string) string { // one run of the status line, as Claude Code starts it
		t.Helper()
		self, _ := os.Executable()
		c := exec.Command(self, "statusline", path)
		c.Stdin = bytes.NewReader(liveDoc())
		out, err := c.CombinedOutput()
		if err != nil {
			t.Errorf("Claude Code would see: %v", err)
		}
		return string(out)
	}
	status := func(path string) string {
		var out strings.Builder
		if err := CLI(nil, Install{Limits: path, Settings: path + ".none", Record: path + ".none"}, "Here", nil, &out); err != nil {
			t.Errorf("status: %v", err)
		}
		return out.String()
	}
	newer := `{"version":4,"limits":[{"another":"form"}],"used_percent":0}`
	for name, c := range map[string]struct{ stored, problem, says, says2 string }{
		"newer":          {newer, "newer", "newer version", "newer version"},
		"newer, similar": {`{"version":99,"limits":{"five_hour":{"used_percent":7,"resets_at":4102444800,"received_at":1}}}`, "newer", "newer version", "newer version"},
		"cut off":        {`{"version":3,"limits":{"five_h`, "damaged", "damaged", "kept as"},
		"empty":          {"", "damaged", "damaged", "kept as"},
		"no version":     {`{"limits":{}}`, "damaged", "damaged", "kept as"},
		"null":           {"null", "damaged", "damaged", "kept as"},
		"wrong form":     {`{"version":3,"limits":7}`, "damaged", "damaged", "kept as"},
	} {
		path := filepath.Join(t.TempDir(), "limits.json")
		_ = os.WriteFile(path, []byte(c.stored), 0o600)
		if r, err := Load(path); Problem(err) != c.problem || len(r.Limits) != 0 {
			t.Errorf("%s: %+v %v", name, r, err)
		}
		if s := status(path); !strings.Contains(s, c.says) || strings.Contains(s, "%") {
			t.Errorf("%s: %s", name, s)
		}
		if out := report(path); out != "" {
			t.Errorf("%s: the status line shows %q", name, out)
		}
		kept := path
		if c.problem == "damaged" {
			kept = Aside(path)
			if r, err := Load(path); err != nil || r.Limits["five_hour"].Used != 23.5 || r.DamagedAt == 0 {
				t.Errorf("%s: did not start anew: %+v %v", name, r, err)
			}
		}
		if b, _ := os.ReadFile(kept); string(b) != c.stored {
			t.Errorf("%s: not kept: %q", name, b)
		}
		if s := status(path); !strings.Contains(s, c.says2) {
			t.Errorf("%s, afterwards: %s", name, s)
		}
		if err := Clear(path, time.Now()); err != nil {
			t.Error(err)
		}
		if s := status(path); !strings.Contains(s, "no reading yet") {
			t.Errorf("%s, cleared: %s", name, s)
		}
	}
	// A file that cannot be opened, as when a virus scanner holds it on Windows, is not a damaged one.
	path := filepath.Join(t.TempDir(), "limits.json")
	_ = os.Mkdir(path, 0o700)
	if err := record(path, liveDoc(), time.Now()); err == nil || Problem(err) != "unreadable" {
		t.Errorf("%v", err)
	}
	if _, err := os.Stat(Aside(path)); err == nil {
		t.Error("it was set aside")
	}
}

func liveDoc() []byte {
	n := time.Now().Unix()
	return doc(23.5, n+3600, 41, n+5*86400)
}
