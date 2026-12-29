package supervisor

import (
	"testing"
	"time"

	"agent-supervisor/internal/observe"
	"agent-supervisor/internal/schema"
)

func seen(pid int, start string, at time.Time) ObservedAgent {
	return ObservedAgent{Management: schema.ManagementUnmanaged, Agent: observe.Agent{Key: "windows:" + start, Host: observe.HostWindows, PID: pid, Provider: observe.Claude, StartedAt: &at}}
}

func TestObserverNeverGuessesActivity(t *testing.T) {
	now, changes := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), 0
	o := newObserver(true, false, func() { changes++ })
	o.now = func() time.Time { return now }
	started := now.Add(-time.Hour)
	status := func(at time.Time, s string) *observe.ClaudeStatus {
		return &observe.ClaudeStatus{At: at, Sessions: []observe.ClaudeSession{{PID: 7, Status: s, Workspace: `D:\w`}}}
	}
	scan := func(c *observe.ClaudeStatus) ObservedAgent {
		t.Helper()
		o.report(observe.HostWindows, []ObservedAgent{seen(7, "a", started)}, c)
		v := o.view()
		if len(v.Agents) != 1 {
			t.Fatalf("%+v", v.Agents)
		}
		return v.Agents[0]
	}
	if a := scan(status(now, "busy")); a.Activity != nil || a.Workspace != "" {
		t.Errorf("status used although it is off: %+v", a)
	}
	o.want = true
	if a := scan(nil); a.Activity != nil {
		t.Errorf("a running process was called active: %+v", a.Activity)
	}
	if a := scan(status(now, "busy")); a.Activity == nil || a.Activity.Status != "busy" || a.Workspace != `D:\w` || !a.FirstSeen.Equal(now) {
		t.Errorf("%+v", a)
	}
	n := changes
	scan(status(now, "busy"))
	if changes != n {
		t.Error("an unchanged scan was announced")
	}
	scan(status(now, "idle"))
	if changes != n+1 {
		t.Error("a new status was not announced")
	}

	first := now
	now = now.Add(2 * time.Minute)
	if v := o.view(); v.Agents[0].Activity != nil {
		t.Error("an old status is still shown")
	}
	if a := scan(status(first, "busy")); a.Activity != nil || !a.FirstSeen.Equal(first) || !a.LastSeen.Equal(now) {
		t.Errorf("stale status accepted, or first seen lost: %+v", a)
	}

	// The PID now belongs to a process that started after the list was made.
	o.report(observe.HostWindows, []ObservedAgent{seen(7, "b", now.Add(-time.Second))}, status(now.Add(-10*time.Second), "busy"))
	if a := o.view().Agents[0]; a.Activity != nil || !a.FirstSeen.Equal(now) {
		t.Errorf("a reused PID inherited the past: %+v", a)
	}

	o.lose(observe.HostWindows, "lost", "gone")
	if v := o.view(); len(v.Agents) != 0 || v.Windows.State != "lost" || v.Windows.SeenAt == nil || v.WSL.State != "starting" {
		t.Errorf("%+v", v)
	}
}
