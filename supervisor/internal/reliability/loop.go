package reliability

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"agent-supervisor/internal/hostgit"
	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/schema"
)

// generatedNoisePrefixes and suffixes filter out build artifacts and bytecode caches
// so running `python3 -m unittest` (which writes __pycache__) never fools the loop detector
// into thinking meaningful source progress occurred.
var ignoredDirs = map[string]bool{
	".git":          true,
	"__pycache__":   true,
	".pytest_cache": true,
	"node_modules":  true,
	"dist":          true,
	"build":         true,
	".next":         true,
	"target":        true,
	".claude":       true,
}

func isNoisePath(rel string) bool {
	norm := filepath.ToSlash(rel)
	parts := strings.Split(norm, "/")
	for _, p := range parts {
		if ignoredDirs[p] {
			return true
		}
	}
	low := strings.ToLower(norm)
	for _, suf := range []string{".pyc", ".pyo", ".log", ".tmp", ".swp", ".db", ".db-wal", ".db-shm"} {
		if strings.HasSuffix(low, suf) {
			return true
		}
	}
	return false
}

const maxFingerprintFile = 4 << 20

// ComputeWorkspaceFingerprint hashes meaningful tracked diffs AND relevant untracked source files,
// explicitly ignoring generated caches and build artifacts.
func ComputeWorkspaceFingerprint(repoDir string) (string, error) {
	h := sha256.New()

	// 1. Tracked staged + unstaged diff (excluding noise paths via pathspec).
	diffOut, err := hostgit.Run(context.Background(), repoDir, "diff", "--no-ext-diff", "--no-textconv", "--ignore-submodules=all", "HEAD")
	if err == nil {
		_, _ = h.Write([]byte("DIFF:"))
		_, _ = h.Write(diffOut)
	}

	// 2. Relevant untracked files (excluding ignored/generated artifacts).
	untrackedOut, err := hostgit.Run(context.Background(), repoDir, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return "", fmt.Errorf("git ls-files untracked: %w", err)
	}
	var files []string
	for _, line := range strings.Split(strings.TrimSpace(string(untrackedOut)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || isNoisePath(line) {
			continue
		}
		files = append(files, line)
	}
	sort.Strings(files)
	for _, rel := range files {
		// Links are not followed: one could lead to an endless device.
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		fi, err := os.Lstat(full)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if fi.Size() > maxFingerprintFile {
			fmt.Fprint(h, "LARGE:", rel, fi.Size(), fi.ModTime().UnixNano())
			continue
		}
		content, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		_, _ = h.Write([]byte("UNTRACKED:" + rel + ":"))
		_, _ = h.Write(content)
	}
	return hex.EncodeToString(h.Sum(nil)[:16]), nil
}

// CommandOutcome represents one failed or succeeded shell/test tool execution fed to the detector.
type CommandOutcome struct {
	SessionID          string
	Provider           string
	ProviderToolCallID string
	CommandSummary     string
	Failed             bool
	WorkspaceHash      string
	OccurredAtUTC      time.Time
}

type sessionLoopState struct {
	seenToolCalls map[string]bool
	lastCmdFP     string
	lastWSHash    string
	streak        int
}

// LoopDetector operates strictly in alert-only mode: it never interrupts or kills a session.
type LoopDetector struct {
	threshold int
	mu        sync.Mutex
	sessions  map[string]*sessionLoopState
}

func NewLoopDetector(threshold int) *LoopDetector {
	if threshold <= 1 {
		threshold = 3
	}
	return &LoopDetector{
		threshold: threshold,
		sessions:  make(map[string]*sessionLoopState),
	}
}

// Observe evaluates a command outcome and returns an alert-only NormalizedEvent if a stuck loop
// is detected (same failing command repeated >= threshold times with no meaningful workspace change).
func (d *LoopDetector) Observe(out CommandOutcome) *schema.NormalizedEvent {
	d.mu.Lock()
	defer d.mu.Unlock()

	st, ok := d.sessions[out.SessionID]
	if !ok {
		st = &sessionLoopState{seenToolCalls: make(map[string]bool)}
		d.sessions[out.SessionID] = st
	}

	// Duplicate lifecycle event protection: same provider_tool_call_id from stream + hook counts ONCE.
	if out.ProviderToolCallID != "" {
		if st.seenToolCalls[out.ProviderToolCallID] {
			return nil
		}
		st.seenToolCalls[out.ProviderToolCallID] = true
	}

	if !out.Failed {
		// Any successful command resets the stuck-failure streak for this session.
		st.streak = 0
		st.lastCmdFP = ""
		st.lastWSHash = out.WorkspaceHash
		return nil
	}

	cmdFP := normalizeCommandFingerprint(out.CommandSummary)
	if cmdFP == "" {
		return nil
	}

	if cmdFP == st.lastCmdFP && out.WorkspaceHash == st.lastWSHash {
		st.streak++
	} else {
		// Either the command changed OR meaningful source files changed between attempts -> reset streak!
		st.lastCmdFP = cmdFP
		st.lastWSHash = out.WorkspaceHash
		st.streak = 1
	}

	if st.streak < d.threshold {
		return nil
	}

	ts := out.OccurredAtUTC
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	return &schema.NormalizedEvent{
		SchemaVersion:       schema.SchemaVersionV1,
		DedupKey:            fmt.Sprintf("reliability:loop:%s:%s:%s:%d", out.SessionID, cmdFP, out.WorkspaceHash, st.streak),
		OccurredAtUTC:       ts.UTC(),
		SupervisorSessionID: out.SessionID,
		Provider:            out.Provider,
		ProviderToolCallID:  out.ProviderToolCallID,
		Channel:             schema.ChannelSupervisor,
		Provenance:          schema.ProvenanceInferred,
		EventType:           schema.EventReliabilityLoopDetected,
		Payload: map[string]any{
			"detector":                       "workspace_aware_command_loop",
			"action":                         "alert_only",
			"repeat_count":                   st.streak,
			"workspace_changed_between_runs": false,
			"command_fingerprint":            cmdFP,
			"command_summary":                redact.TruncateSummary(out.CommandSummary, 160),
		},
	}
}

func normalizeCommandFingerprint(cmd string) string {
	norm := strings.Join(strings.Fields(strings.TrimSpace(cmd)), " ")
	if norm == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:8])
}
