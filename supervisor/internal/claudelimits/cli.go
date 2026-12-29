package claudelimits

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const explain = `Claude Code tells its status line how much of your 5-hour and weekly limits is used.
limctl can note those numbers. For that, one setting of Claude Code has to change.

Kept:      the percentages, their reset times, and when limctl received them. To tell new numbers from
           repeated ones: a scrambled mark for each session and how long it has waited for answers.
Not kept:  everything else Claude Code passes along, such as folders and transcript locations.
Limits:    works in terminal sessions of Claude Pro and Max, after the first answer. Claude Code does not
           say which account it is.`

const clearing = `If you switched accounts, first close the Claude Code sessions that still use the old one. They would
bring its numbers back. New numbers come with the next answer. No setting of Claude Code changes.`

// CLI runs "claude-limits [status | on | off | clear]". where names the system for the person.
func CLI(args []string, in Install, where string, stdin io.Reader, out io.Writer) error {
	verb := "status"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		verb, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("claude-limits "+verb, flag.ContinueOnError)
	yes := fs.Bool("yes", false, "do not ask")
	dry := fs.Bool("dry-run", false, "show the change, but do not make it")
	dir := fs.String("claude-dir", "", "Claude Code's settings directory (default: CLAUDE_CONFIG_DIR, or .claude in your home)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir != "" {
		d, err := filepath.Abs(*dir)
		if err != nil {
			return err
		}
		in.Settings = filepath.Join(d, "settings.json")
	}
	switch verb {
	case "status":
		return in.status(where, out)
	case "clear":
		if err := Clear(in.Limits, time.Now()); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s: the readings are cleared.\n%s\n", where, clearing)
		return nil
	case "on", "off":
	default:
		return errors.New("usage: claude-limits [status | on | off | clear] [--dry-run] [--yes]")
	}
	plan := in.On
	if verb == "off" {
		plan = in.Off
	} else {
		fmt.Fprintf(out, "%s\n\n", explain)
	}
	p, err := plan()
	if errors.Is(err, ErrOff) {
		_ = os.Remove(in.Record) // nothing of ours is left
	}
	if errors.Is(err, ErrOn) || errors.Is(err, ErrOff) {
		fmt.Fprintf(out, "%s: nothing to do, %v.\n", where, err)
		return nil
	}
	if err != nil {
		return err
	}
	show := func(s string) string {
		if s == "" {
			return "(none)"
		}
		return s
	}
	fmt.Fprintf(out, "%s\nFile:    %s\nSetting: statusLine\n\n- %s\n+ %s\n\n", where, p.Settings, show(p.Before), show(p.After))
	if p.c.Original != "" {
		fmt.Fprint(out, "Your own status line stays. It gets the same input and shows the same output, also if limctl is removed.\n")
	}
	if *dry {
		fmt.Fprintln(out, "Nothing was changed.")
		return nil
	}
	if !*yes {
		fmt.Fprint(out, "Make this change? Type yes: ")
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		if strings.TrimSpace(line) != "yes" {
			fmt.Fprintln(out, "\nNothing was changed.")
			return nil
		}
	}
	if err := in.Apply(p); err != nil {
		return err
	}
	if verb == "on" {
		fmt.Fprintln(out, "Done. The numbers appear after the next answer in a Claude Code terminal session.\nUndo: limctl claude-limits off"+in.Flag)
		return nil
	}
	fmt.Fprintln(out, "Done. The status line is as it was.")
	return nil
}

func ago(d time.Duration) string {
	if d < time.Minute {
		return "just now"
	}
	return strings.TrimSuffix(d.Truncate(time.Minute).String(), "0s") + " ago"
}

func (in Install) status(where string, out io.Writer) error {
	state := "off. Turn it on with: limctl claude-limits on" + in.Flag
	if in.IsOn() {
		state = "on"
	}
	fmt.Fprintf(out, "%s: %s\n", where, state)
	r, err := Load(in.Limits)
	if errors.Is(err, os.ErrNotExist) || err == nil && len(r.Limits) == 0 && r.DamagedAt == 0 {
		fmt.Fprintln(out, "  no reading yet")
		return nil
	}
	switch Problem(err) {
	case "newer":
		fmt.Fprintf(out, "  These readings were stored by a newer version of limctl. They are kept as they are, and this version adds nothing.\n  Install the newer version again, or start anew with: limctl claude-limits clear%s\n", in.Flag)
		return nil
	case "damaged":
		fmt.Fprintf(out, "  The stored readings are damaged. With the next answer limctl keeps them as\n  %s and starts anew.\n", Aside(in.Limits))
		return nil
	case "unreadable":
		return fmt.Errorf("the stored readings cannot be opened at the moment: %w", err)
	}
	if r.DamagedAt > 0 {
		fmt.Fprintf(out, "  On %s the stored readings were damaged. They are kept as\n  %s, and limctl started anew.\n", time.UnixMilli(r.DamagedAt).Format("Mon 15:04"), Aside(in.Limits))
	}
	var names []string
	for n := range r.Limits {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		w := r.Limits[n]
		used := fmt.Sprintf("%.0f%% used, resets %s", w.Used, time.Unix(w.ResetsAt, 0).Format("Mon 15:04"))
		if time.Now().Unix() >= w.ResetsAt {
			used = "has reset since the last reading"
		} else if w.Lower != nil {
			used = fmt.Sprintf("uncertain: %.0f%% or %.0f%% used, resets %s", *w.Lower, w.Used, time.Unix(w.ResetsAt, 0).Format("Mon 15:04"))
		}
		fmt.Fprintf(out, "  %-9s %s, received %s\n", map[string]string{"five_hour": "5-hour", "seven_day": "weekly"}[n], used, ago(time.Since(time.UnixMilli(w.ReceivedAt))))
	}
	if r.JumpedAt > 0 {
		fmt.Fprintf(out, "  On %s a session reported other reset times. The provider may have reset a limit early, or two accounts are in use.\n  After switching accounts: limctl claude-limits clear%s\n", time.UnixMilli(r.JumpedAt).Format("Mon 15:04"), in.Flag)
	}
	return nil
}
