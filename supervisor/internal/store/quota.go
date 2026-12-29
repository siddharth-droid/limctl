package store

import (
	"context"
	"fmt"
	"time"

	"agent-supervisor/internal/redact"
	"agent-supervisor/internal/schema"
)

// RecordQuota stores an account reading that belongs to no session.
func (s *SQLiteStore) RecordQuota(ctx context.Context, provider string, q schema.QuotaPayload, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	profile := q.AccountProfileID
	if profile == "" {
		profile = redact.OpaqueProfileID(provider, "")
	}
	key := fmt.Sprintf("%s:account:%s:%d", provider, q.Source, at.UnixNano())
	if err := insertQuotaTx(ctx, tx, provider, profile, key, q, at.UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return tx.Commit()
}

// ForgetQuota deletes readings of a provider up to a time. An empty account or window means all of them.
func (s *SQLiteStore) ForgetQuota(ctx context.Context, provider, account, window string, until time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM quota_snapshots WHERE provider = ? AND (? = '' OR account_profile_id = ?) AND (? = '' OR window_id = ?)
		AND julianday(observed_at_utc) <= julianday(?)`, provider, account, account, window, window, until.UTC().Format(time.RFC3339Nano))
	return err
}

// QuotaPoint is one earlier reading of a window.
type QuotaPoint struct {
	Provider    string  `json:"provider"`
	Account     string  `json:"account"`
	Bucket      string  `json:"bucket"`
	Window      string  `json:"window"`
	At          string  `json:"at"`
	UsedPercent float64 `json:"used_percent"`
	ResetsAt    string  `json:"resets_at,omitempty"`
}

const maxQuotaPoints = 5000

// QuotaHistory returns the last reading of every step, oldest first. Several sessions on one account
// report the same window, so grouping by account and window counts it once.
func (s *SQLiteStore) QuotaHistory(ctx context.Context, since time.Time, step time.Duration) ([]QuotaPoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `
		SELECT provider, account_profile_id, rate_limit_bucket, window_id, observed_at_utc, utilization_pct, COALESCE(resets_at_utc, '')
		FROM quota_snapshots WHERE rowid IN (
			SELECT MAX(rowid) FROM quota_snapshots
			WHERE utilization_pct IS NOT NULL AND julianday(observed_at_utc) >= julianday(?)
			GROUP BY provider, account_profile_id, rate_limit_bucket, window_id, CAST(strftime('%s', observed_at_utc) AS INTEGER) / ?)
		ORDER BY rowid DESC LIMIT ?`, since.UTC().Format(time.RFC3339), int64(step/time.Second), maxQuotaPoints)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []QuotaPoint{}
	for rows.Next() {
		var p QuotaPoint
		if err := rows.Scan(&p.Provider, &p.Account, &p.Bucket, &p.Window, &p.At, &p.UsedPercent, &p.ResetsAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}
