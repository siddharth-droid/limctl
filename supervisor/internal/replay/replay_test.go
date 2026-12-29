package replay

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/schema"
	"agent-supervisor/internal/store"
)

const portableFixturesDir = "testdata"

func TestOfflineReplayClaudeAndCodexIdempotentAndAttributed(t *testing.T) {
	claudeStream := filepath.Join(portableFixturesDir, "claude-stream.jsonl")
	claudeHooks := filepath.Join(portableFixturesDir, "claude-hooks.jsonl")
	codexRPC := filepath.Join(portableFixturesDir, "codex-rpc.jsonl")

	for _, p := range []string{claudeStream, claudeHooks, codexRPC} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("committed portable fixture missing %s: %v", p, err)
		}
	}

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "replay.db"))
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	defer st.Close()

	claudeCtx := ReplayContext{
		SupervisorSessionID: "sess_claude_exp002",
		AccountProfileID:    redact.OpaqueProfileID("claude-code", "personal-pro-local"),
		RepoID:              "sha256:50d8fae",
		WorktreePath:        "/tmp/agent-sup-poc/run-20261222T065746Z/worktrees/wt-claude",
		Branch:              "feat/claude-spike",
	}
	codexCtx := ReplayContext{
		SupervisorSessionID: "sess_codex_exp003",
		AccountProfileID:    redact.OpaqueProfileID("codex", "personal-plus-local"),
		RepoID:              "sha256:50d8fae",
		WorktreePath:        "/tmp/agent-sup-poc/run-20261222T065746Z/worktrees/wt-codex",
		Branch:              "feat/codex-spike",
	}

	if err := st.CreateSession(ctx, store.SessionRecord{
		SessionID:        claudeCtx.SupervisorSessionID,
		Provider:         "claude-code",
		AccountProfileID: claudeCtx.AccountProfileID,
		State:            schema.SessionStarting,
		RepoID:           claudeCtx.RepoID,
		WorktreePath:     claudeCtx.WorktreePath,
		Branch:           claudeCtx.Branch,
	}); err != nil {
		t.Fatalf("create claude session: %v", err)
	}
	if err := st.CreateSession(ctx, store.SessionRecord{
		SessionID:        codexCtx.SupervisorSessionID,
		Provider:         "codex",
		AccountProfileID: codexCtx.AccountProfileID,
		State:            schema.SessionStarting,
		RepoID:           codexCtx.RepoID,
		WorktreePath:     codexCtx.WorktreePath,
		Branch:           codexCtx.Branch,
	}); err != nil {
		t.Fatalf("create codex session: %v", err)
	}

	claudeStreamEvs, err := MapClaudeStreamFile(claudeStream, claudeCtx)
	if err != nil {
		t.Fatalf("map claude stream: %v", err)
	}
	claudeHookEvs, err := MapClaudeHooksFile(claudeHooks, claudeCtx)
	if err != nil {
		t.Fatalf("map claude hooks: %v", err)
	}
	codexEvs, err := MapCodexRPCFile(codexRPC, codexCtx)
	if err != nil {
		t.Fatalf("map codex rpc: %v", err)
	}

	ingestAll := func(pass int) (inserted, duplicates int) {
		for _, batch := range [][]schema.NormalizedEvent{claudeStreamEvs, claudeHookEvs, codexEvs} {
			for _, ev := range batch {
				res, err := st.IngestEvent(ctx, ev)
				if err != nil {
					t.Fatalf("pass %d ingest %s (%s): %v", pass, ev.EventType, ev.DedupKey, err)
				}
				if res.Duplicate {
					duplicates++
				} else {
					inserted++
				}
			}
		}
		return inserted, duplicates
	}

	ins1, dup1 := ingestAll(1)
	if ins1 == 0 {
		t.Fatalf("expected non-zero events ingested on pass 1")
	}
	t.Logf("Pass 1: inserted=%d duplicates=%d (Claude stream repeats same message.id across blocks!)", ins1, dup1)

	evCount1, _ := st.CountRows(ctx, "events")
	toolCount1, _ := st.CountRows(ctx, "tool_executions")
	usageCount1, _ := st.CountRows(ctx, "usage_snapshots")
	quotaCount1, _ := st.CountRows(ctx, "quota_snapshots")

	// Replay every capture a second time: MUST produce 0 new inserts!
	ins2, dup2 := ingestAll(2)
	if ins2 != 0 {
		t.Fatalf("expected 0 new inserts on second replay, got %d (dups=%d)", ins2, dup2)
	}
	evCount2, _ := st.CountRows(ctx, "events")
	toolCount2, _ := st.CountRows(ctx, "tool_executions")
	usageCount2, _ := st.CountRows(ctx, "usage_snapshots")
	quotaCount2, _ := st.CountRows(ctx, "quota_snapshots")
	if evCount1 != evCount2 || toolCount1 != toolCount2 || usageCount1 != usageCount2 || quotaCount1 != quotaCount2 {
		t.Fatalf("row counts drifted on replay: (%d,%d,%d,%d) vs (%d,%d,%d,%d)",
			evCount1, toolCount1, usageCount1, quotaCount1, evCount2, toolCount2, usageCount2, quotaCount2)
	}

	// Verify Claude Code usage: authoritative terminal model summary (no double-counting with message rows!)
	claudeUsage, err := st.GetSessionUsageSummary(ctx, claudeCtx.SupervisorSessionID)
	if err != nil {
		t.Fatalf("claude usage summary: %v", err)
	}
	if claudeUsage.AuthoritativeScope != schema.UsageScopeModel {
		t.Fatalf("expected claude authoritative scope 'model', got %q", claudeUsage.AuthoritativeScope)
	}
	if claudeUsage.OutputTokens == nil || *claudeUsage.OutputTokens != 718 {
		t.Fatalf("expected claude output tokens 718, got %v", claudeUsage.OutputTokens)
	}
	if claudeUsage.CostUSD == nil || *claudeUsage.CostUSD != 0.085653 {
		t.Fatalf("expected claude cost 0.085653, got %v", claudeUsage.CostUSD)
	}
	if claudeUsage.CostBasis != schema.CostBasisListEquivalent || claudeUsage.BillingStatus != schema.BillingProviderReportedEst {
		t.Fatalf("unexpected claude billing semantics: basis=%q billing=%q", claudeUsage.CostBasis, claudeUsage.BillingStatus)
	}

	// Verify Codex cumulative usage: MUST be latest cumulative 36653 (NOT summed 11997+24191+36653!)
	codexUsage, err := st.GetSessionUsageSummary(ctx, codexCtx.SupervisorSessionID)
	if err != nil {
		t.Fatalf("codex usage summary: %v", err)
	}
	if codexUsage.TotalTokens == nil || *codexUsage.TotalTokens != 36653 {
		t.Fatalf("expected codex cumulative total 36653 (never summed!), got %v", codexUsage.TotalTokens)
	}
	if codexUsage.CostUSD != nil || codexUsage.CostBasis != schema.CostBasisUnavailable || codexUsage.BillingStatus != schema.BillingUnavailable {
		t.Fatalf("expected codex cost explicitly unavailable (nil), got cost=%v basis=%q billing=%q", codexUsage.CostUSD, codexUsage.CostBasis, codexUsage.BillingStatus)
	}

	// Verify exact captured quotas for Claude Code and Codex
	claudeQuotas, err := st.GetLatestQuotas(ctx, "claude-code", "")
	if err != nil || len(claudeQuotas) != 2 {
		t.Fatalf("expected 2 claude quota windows, got %d (err=%v)", len(claudeQuotas), err)
	}
	for _, q := range claudeQuotas {
		if q.WindowID == "five_hour" && (q.UtilizationPct == nil || *q.UtilizationPct != 25.0) {
			t.Fatalf("expected claude five_hour=25.0, got %+v", q)
		}
		if q.WindowID == "seven_day" && (q.UtilizationPct == nil || *q.UtilizationPct != 86.0) {
			t.Fatalf("expected claude seven_day=86.0, got %+v", q)
		}
	}

	codexQuotas, err := st.GetLatestQuotas(ctx, "codex", "")
	if err != nil || len(codexQuotas) != 2 {
		t.Fatalf("expected 2 codex quota windows, got %d (err=%v)", len(codexQuotas), err)
	}
	for _, q := range codexQuotas {
		if q.RateLimitBucket != "codex" {
			t.Fatalf("expected codex bucket 'codex', got %q", q.RateLimitBucket)
		}
		if q.WindowID == "primary" && (q.UtilizationPct == nil || *q.UtilizationPct != 67.0 || q.DurationSeconds == nil || *q.DurationSeconds != 18000) {
			t.Fatalf("expected codex primary=67%% 18000s, got %+v", q)
		}
		if q.WindowID == "secondary" && (q.UtilizationPct == nil || *q.UtilizationPct != 53.0 || q.DurationSeconds == nil || *q.DurationSeconds != 604800) {
			t.Fatalf("expected codex secondary=53%% 604800s, got %+v", q)
		}
		// Unavailable fields on Codex must remain NULL (nil), never fabricated false/""!
		if q.OverageEnabled != nil || q.Status != nil {
			t.Fatalf("expected unavailable codex quota fields to remain nil, got overage=%v status=%v", q.OverageEnabled, q.Status)
		}
	}

	// Verify session attribution & separation of reported sandbox vs verified enforcement
	cs, err := st.GetSession(ctx, claudeCtx.SupervisorSessionID)
	if err != nil || cs.Provider != "claude-code" || cs.State != schema.SessionCompleted || cs.VerifiedEnforcementJSON != nil {
		t.Fatalf("unexpected claude session state: %+v (err=%v)", cs, err)
	}
	xs, err := st.GetSession(ctx, codexCtx.SupervisorSessionID)
	if err != nil || xs.Provider != "codex" || xs.State != schema.SessionAwaitingInput || xs.VerifiedEnforcementJSON != nil {
		t.Fatalf("unexpected codex session state: %+v (err=%v)", xs, err)
	}
	if xs.ReportedSandboxJSON == nil || !strings.Contains(*xs.ReportedSandboxJSON, "readOnly") {
		t.Fatalf("expected codex reported sandbox JSON to preserve readOnly claim, got %v", xs.ReportedSandboxJSON)
	}
}
