package replay

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/schema"
)

// MapCodexRPCFile replays a Codex app-server JSON-RPC capture through CodexRPCMapper, the same code
// that maps live messages, so fixture tests cover the production path.
func MapCodexRPCFile(path string, rctx ReplayContext) ([]schema.NormalizedEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var events []schema.NormalizedEvent
	mapper := NewCodexRPCMapper(rctx)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for lineNum := 1; scanner.Scan(); lineNum++ {
		var rec struct {
			TS  string         `json:"ts"`
			Dir string         `json:"dir"`
			Msg map[string]any `json:"msg"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil || rec.Dir != "server->client" {
			continue
		}
		occurred := parseTimestampOr(rec.TS, time.Unix(1797926700+int64(lineNum), 0).UTC())
		events = append(events, mapper.MapServerMessage(rec.Msg, occurred)...)
	}
	return events, scanner.Err()
}

func mapCodexQuota(container map[string]any, source string, seq int, threadID, profileID, providerVersion string, occurred time.Time, rctx ReplayContext) *schema.NormalizedEvent {
	var windows []schema.QuotaWindow
	var planType *string

	extractBuckets := func(bucketName string, rl map[string]any) {
		if pt, ok := rl["planType"].(string); ok && pt != "" {
			planType = &pt
		}
		for _, winID := range []string{"primary", "secondary"} {
			wm, ok := rl[winID].(map[string]any)
			if !ok {
				continue
			}
			var dur *int64
			if mins, ok := jsonInt64(wm["windowDurationMins"]); ok {
				d := mins * 60
				dur = &d
			}
			util := jsonFloat64Ptr(wm["usedPercent"])
			var resetsUTC *string
			if ts, ok := jsonInt64(wm["resetsAt"]); ok {
				s := time.Unix(ts, 0).UTC().Format(time.RFC3339)
				resetsUTC = &s
			}
			windows = append(windows, schema.QuotaWindow{
				Bucket:          bucketName,
				WindowID:        winID,
				DurationSeconds: dur,
				UtilizationPct:  util,
				ResetsAtUTC:     resetsUTC,
				Status:          nil, // Codex does not report per-window status string -> leave NULL
			})
		}
	}

	if byID, ok := container["rateLimitsByLimitId"].(map[string]any); ok && len(byID) > 0 {
		for bucket, val := range byID {
			if m, ok := val.(map[string]any); ok {
				extractBuckets(bucket, m)
			}
		}
	} else if rl, ok := container["rateLimits"].(map[string]any); ok {
		bucket, _ := rl["limitId"].(string)
		if bucket == "" {
			bucket = "codex"
		}
		extractBuckets(bucket, rl)
	}
	if len(windows) == 0 {
		return nil
	}

	if profileID == "" {
		if acctID, ok := container["accountId"].(string); ok && acctID != "" {
			profileID = redact.OpaqueProfileID("codex", acctID)
		}
	}

	return &schema.NormalizedEvent{
		SchemaVersion:       schema.SchemaVersionV1,
		DedupKey:            fmt.Sprintf("codex:%s:quota:%s:%s:%d%s", nonEmpty(threadID, "acct"), rctx.SupervisorSessionID, source, seq, rctx.run()),
		OccurredAtUTC:       occurred,
		SupervisorSessionID: rctx.SupervisorSessionID,
		Provider:            "codex",
		ProviderVersion:     providerVersion,
		AccountProfileID:    profileID,
		ProviderSessionID:   threadID,
		RepoID:              rctx.RepoID,
		WorktreePath:        rctx.WorktreePath,
		Branch:              rctx.Branch,
		Channel:             schema.ChannelJSONRPC,
		Provenance:          schema.ProvenanceObserved,
		EventType:           schema.EventQuotaUpdated,
		Quota: &schema.QuotaPayload{
			AccountProfileID: profileID,
			PlanType:         planType,
			Source:           source,
			OverageEnabled:   nil, // Unavailable on Codex Plus -> keep NULL
			IsUsingOverage:   nil,
			Windows:          windows,
		},
		Payload: map[string]any{
			"source":       source,
			"window_count": len(windows),
		},
	}
}
