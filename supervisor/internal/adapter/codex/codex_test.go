package codex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

// fakeAppServer speaks just enough of the app-server protocol to drive RunAppServerTurn offline.
// After the in-flight item/started it runs ENDING.
const fakeAppServer = `#!/bin/sh
say() { printf '%s\n' "$1"; }
while read -r line; do
  case "$line" in
    *'"method":"initialize"'*) say '{"id":1,"result":{}}' ;;
    *'"id":2,'*) say '{"id":2,"result":{}}' ;;
    *'"id":3,'*) say '{"id":3,"result":{}}' ;;
    *'"id":4,'*) say '{"id":4,"result":{"config":{}}}' ;;
    *'"method":"thread/start"'*) say '{"id":5,"result":{"model":"m","sandbox":{"type":"readOnly","networkAccess":false},"approvalPolicy":"on-request","approvalsReviewer":"user","thread":{"id":"th"}}}' ;;
    *'"method":"turn/start"'*)
      say '{"method":"turn/started","params":{"threadId":"th","turn":{"id":"t1"}}}'
      say '{"method":"item/started","params":{"threadId":"th","turnId":"t1","item":{"id":"exec-1","type":"commandExecution","status":"inProgress","command":"sleep 6"}}}'
      ENDING ;;
    *'"id":7,'*) say '{"id":7,"result":{}}' ;;
  esac
done
`

func TestRunAppServerTurnSettlesInFlightTool(t *testing.T) {
	for _, tc := range []struct {
		name, ending string
		session      schema.SessionState
		tool, reason string
	}{
		{"interrupted", `say '{"method":"turn/completed","params":{"threadId":"th","turn":{"id":"t1","status":"interrupted"}}}'`,
			schema.SessionInterrupted, "unknown", "turn_interrupted"},
		{"server dies mid-tool", "exit 3", schema.SessionFailed, "unknown", "session_failed"},
		{"server exits 0 mid-tool", "exit 0", schema.SessionUnknown, "unknown", "session_unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			bin := filepath.Join(dir, "codex")
			script := []byte(strings.Replace(fakeAppServer, "ENDING", tc.ending, 1))
			if err := os.WriteFile(bin, script, 0o755); err != nil {
				t.Fatal(err)
			}
			st, err := store.Open(ctx, filepath.Join(dir, "a.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if err := st.CreateSession(ctx, store.SessionRecord{SessionID: "s", Provider: "codex", State: schema.SessionStarting, WorktreePath: dir}); err != nil {
				t.Fatal(err)
			}
			res := RunAppServerTurn(ctx, st, RunConfig{CodexBin: bin, SupervisorSessionID: "s", WorktreePath: dir, Timeout: 20 * time.Second})

			s, _ := st.GetSession(ctx, "s")
			if s.State != tc.session || s.TaskOutcome != schema.TaskOutcomeUncertain || s.PID != nil {
				t.Fatalf("session: %+v (res=%+v)", s, res)
			}
			// Recorded at launch; retained after exit as the identity of the last process.
			if s.ProcessStartTicks == nil || s.ProcessBootID == nil {
				t.Fatalf("process identity was not captured at launch: %+v", s)
			}
			tools, _ := st.ListToolExecutions(ctx, "s")
			if len(tools) != 1 || tools[0].Status != tc.tool || tools[0].StatusReason != tc.reason || tools[0].ExitCode != nil {
				t.Fatalf("tools: %+v", tools)
			}
		})
	}
}
