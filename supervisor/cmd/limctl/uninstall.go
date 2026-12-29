package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"agent-supervisor/internal/claudelimits"
	"agent-supervisor/internal/config"
)

// uninstall undoes what limctl changed elsewhere and removes the programs. Data stays unless asked otherwise.
func uninstall(args []string) error {
	fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
	yes := fs.Bool("yes", false, "do not ask")
	data := fs.Bool("data", false, "also delete limctl's own data and settings")
	_ = fs.Parse(args)
	in := bufio.NewReader(os.Stdin)
	ask := func(q string) bool {
		if *yes {
			return true
		}
		fmt.Printf("%s Type yes: ", q)
		line, _ := in.ReadString('\n')
		return strings.TrimSpace(line) == "yes"
	}

	inst, where, err := ownLimits()
	if err != nil {
		return err
	}
	stays := false // a status line that still names limctl
	if inst.IsOn() {
		if ask("Claude Code's status line reports limits to limctl. Put it back as it was?") {
			if err := claudelimits.CLI([]string{"off", "--yes"}, inst, where, nil, os.Stdout); err != nil {
				return err
			}
		}
		stays = inst.IsOn()
	}
	helper := helperPath()
	if helper != "" && (*yes || ask("Do the same on Windows, if it was turned on there?")) {
		if err := windowsLimits([]string{"off", "--yes"}); err != nil {
			fmt.Fprintln(os.Stderr, "limctl:", err)
		}
	}

	state, err := stateDir("", false)
	if err != nil {
		return err
	}
	conf, err := config.DefaultPath()
	if err != nil {
		return err
	}
	dirs := []string{}
	for _, d := range []string{state, state + "-demo", filepath.Dir(conf)} {
		if _, err := os.Stat(d); err == nil {
			dirs = append(dirs, d)
		}
	}
	if *data && !stays && len(dirs) > 0 && ask(fmt.Sprintf("Delete limctl's data in %s?", strings.Join(dirs, ", "))) {
		for _, d := range dirs {
			if err := os.RemoveAll(d); err != nil {
				return err
			}
		}
		dirs = nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if ask(fmt.Sprintf("Remove %s?", self)) {
		if helper != "" {
			_ = os.Remove(helper)
		}
		if err := os.Remove(self); err != nil {
			return err
		}
		fmt.Println("The programs are removed.")
	}
	if stays {
		fmt.Println("The status line still names limctl. That does no harm: without limctl your own status line gets everything directly.")
	}
	if len(dirs) > 0 {
		fmt.Printf("\nStill there: readings of your limits, sessions, saved conversations and settings, in\n  %s\nDelete these folders if you do not need them.\n", strings.Join(dirs, "\n  "))
	}
	return nil
}
