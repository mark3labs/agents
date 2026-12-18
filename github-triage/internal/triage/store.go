package triage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite" // Register the SQLite database/sql driver.
)

// Store keeps what the triage knows about each PR between polls, the plan
// each run computed, and the actions each run took. The BONNIE journal
// keeps run events; this keeps the facts the policy compares.
type Store struct {
	db *sql.DB
	// Serialize identical misses without locking the database during inference.
	decisionLocks [64]sync.Mutex
}

// PRState is one PR's row.
type PRState struct {
	Number int
	// UpdatedAt is GitHub's updated_at at the last poll that looked at it.
	UpdatedAt string
	// Fingerprint covers the activity that should trigger a triage: head
	// commit, title, body, draft flag and comments and reviews by anyone
	// but this bot. The bot's own labels and comments never retrigger it.
	Fingerprint string
	// TriagedFingerprint is the fingerprint the last finished triage saw.
	TriagedFingerprint string
	TriagedDry         bool
	Status             string
	AwaitingSince      string
	LastNudge          string
	Summary            string
	TriagedAt          string
}

const schema = `
CREATE TABLE IF NOT EXISTS prs (
  repo TEXT NOT NULL, number INTEGER NOT NULL,
  updated_at TEXT NOT NULL DEFAULT '', fingerprint TEXT NOT NULL DEFAULT '',
  triaged_fingerprint TEXT NOT NULL DEFAULT '', triaged_dry INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT '', awaiting_since TEXT NOT NULL DEFAULT '',
  last_nudge TEXT NOT NULL DEFAULT '', summary TEXT NOT NULL DEFAULT '',
  triaged_at TEXT NOT NULL DEFAULT '', closed INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (repo, number));
CREATE TABLE IF NOT EXISTS decision_cache (
  input_sha256 BLOB PRIMARY KEY, result TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS plans (
  run_id TEXT PRIMARY KEY, repo TEXT NOT NULL, number INTEGER NOT NULL,
  head_sha TEXT NOT NULL, plan TEXT NOT NULL, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS actions (
  run_id TEXT NOT NULL, kind TEXT NOT NULL, detail TEXT NOT NULL,
  dry INTEGER NOT NULL, at TEXT NOT NULL,
  PRIMARY KEY (run_id, kind));
`

// OpenStore opens the settings-scoped store, creating it on first use. Every
// repository shares it; its rows are keyed by repository.
func OpenStore(ctx context.Context, s *Settings) (*Store, error) {
	s.storeMu.Lock()
	defer s.storeMu.Unlock()

	if s.store != nil {
		return s.store, nil
	}

	const stateDirMode = 0o750

	err := os.MkdirAll(filepath.Dir(s.StatePath), stateDirMode)
	if err != nil {
		return nil, fmt.Errorf("triage: state dir: %w", err)
	}

	db, err := sql.Open("sqlite", "file:"+s.StatePath+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, fmt.Errorf("triage: open state: %w", err)
	}

	db.SetMaxOpenConns(1)

	_, err = db.ExecContext(ctx, schema)
	if err != nil {
		return nil, fmt.Errorf("triage: state schema: %w", errors.Join(err, db.Close()))
	}

	s.store = new(Store)
	s.store.db = db

	return s.store, nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// PR returns a PR's row, or a zero row with Number set.
func (s *Store) PR(ctx context.Context, repo string, n int) (PRState, error) {
	var st PRState

	st.Number = n

	var dry int

	err := s.db.QueryRowContext(ctx, `SELECT updated_at, fingerprint, triaged_fingerprint, triaged_dry,
		status, awaiting_since, last_nudge, summary, triaged_at FROM prs WHERE repo=? AND number=?`, repo, n).
		Scan(&st.UpdatedAt, &st.Fingerprint, &st.TriagedFingerprint, &dry,
			&st.Status, &st.AwaitingSince, &st.LastNudge, &st.Summary, &st.TriagedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}

	st.TriagedDry = dry != 0
	if err != nil {
		return st, fmt.Errorf("read PR: %w", err)
	}

	return st, nil
}

// OpenNumbers returns the PRs the store believes are open.
func (s *Store) OpenNumbers(ctx context.Context, repo string) (map[int]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT number FROM prs WHERE repo=? AND closed=0`, repo)
	if err != nil {
		return nil, fmt.Errorf("list open PRs: %w", err)
	}

	defer func() { _ = rows.Close() }() // Read-only query; rows.Err reports iteration errors.

	out := map[int]bool{}

	for rows.Next() {
		var n int

		err = rows.Scan(&n)
		if err != nil {
			return nil, fmt.Errorf("scan PR number: %w", err)
		}

		out[n] = true
	}

	err = rows.Err()
	if err != nil {
		return out, fmt.Errorf("iterate open PRs: %w", err)
	}

	return out, nil
}

// Observe records what a poll saw for an open PR.
func (s *Store) Observe(ctx context.Context, repo string, n int, updatedAt, fingerprint string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO prs (repo, number, updated_at, fingerprint) VALUES (?,?,?,?)
		ON CONFLICT(repo, number) DO UPDATE SET updated_at=excluded.updated_at, fingerprint=excluded.fingerprint, closed=0`,
		repo, n, updatedAt, fingerprint)
	if err != nil {
		return fmt.Errorf("observe PR: %w", err)
	}

	return nil
}

// MarkClosed records that a PR is no longer open.
func (s *Store) MarkClosed(ctx context.Context, repo string, n int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE prs SET closed=1 WHERE repo=? AND number=?`, repo, n)
	if err != nil {
		return fmt.Errorf("mark PR closed: %w", err)
	}

	return nil
}

// SavePlan inserts a plan once. Recorded actions must never refer to a replacement plan.
func (s *Store) SavePlan(ctx context.Context, runID string, p *Plan) error {
	data, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("encode plan: %w", err)
	}

	_, err = s.db.ExecContext(ctx, `INSERT INTO plans (run_id, repo, number, head_sha, plan, created_at)
		VALUES (?,?,?,?,?,?)`,
		runID, p.Repo, p.Number, p.HeadSHA, string(data), now())
	if err != nil {
		return fmt.Errorf("save plan: %w", err)
	}

	return nil
}

// Plan returns the run's plan, or nil.
func (s *Store) Plan(ctx context.Context, runID string) (*Plan, error) {
	var data string

	err := s.db.QueryRowContext(ctx, `SELECT plan FROM plans WHERE run_id=?`, runID).Scan(&data)

	var p *Plan

	switch {
	case errors.Is(err, sql.ErrNoRows):
	// A missing plan is a successful lookup with no result.
	case err != nil:
		return nil, fmt.Errorf("read plan: %w", err)
	default:
		p = new(Plan)

		err = json.Unmarshal([]byte(data), p)
		if err != nil {
			return p, fmt.Errorf("decode plan: %w", err)
		}
	}

	return p, nil
}

// RecordAction notes that a run performed (or, dry, would perform) an action.
func (s *Store) RecordAction(ctx context.Context, runID, kind, detail string, dry bool) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO actions (run_id, kind, detail, dry, at) VALUES (?,?,?,?,?)
		ON CONFLICT(run_id, kind) DO UPDATE SET detail=excluded.detail, dry=excluded.dry, at=excluded.at`,
		runID, kind, detail, boolInt(dry), now())
	if err != nil {
		return fmt.Errorf("record action: %w", err)
	}

	return nil
}

// Actions returns the kinds of action a run recorded.
func (s *Store) Actions(ctx context.Context, runID string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT kind FROM actions WHERE run_id=?`, runID)
	if err != nil {
		return nil, fmt.Errorf("list actions: %w", err)
	}

	defer func() { _ = rows.Close() }() // Read-only query; rows.Err reports iteration errors.

	out := map[string]bool{}

	for rows.Next() {
		var k string

		err = rows.Scan(&k)
		if err != nil {
			return nil, fmt.Errorf("scan action: %w", err)
		}

		out[k] = true
	}

	err = rows.Err()
	if err != nil {
		return out, fmt.Errorf("iterate actions: %w", err)
	}

	return out, nil
}

// FinishTriage records a finished triage of a plan's fingerprint.
func (s *Store) FinishTriage(ctx context.Context, p *Plan, summary string, dry bool, nudged bool) error {
	nudge := p.LastNudge
	if nudged {
		nudge = now()
	}

	_, err := s.db.ExecContext(ctx, `INSERT INTO prs (repo, number, fingerprint, triaged_fingerprint, triaged_dry,
		status, awaiting_since, last_nudge, summary, triaged_at, closed) VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(repo, number) DO UPDATE SET triaged_fingerprint=excluded.triaged_fingerprint,
		triaged_dry=excluded.triaged_dry, status=excluded.status, awaiting_since=excluded.awaiting_since,
		last_nudge=CASE WHEN excluded.last_nudge<>'' THEN excluded.last_nudge ELSE prs.last_nudge END,
		summary=excluded.summary, triaged_at=excluded.triaged_at, closed=excluded.closed`,
		p.Repo, p.Number, p.Fingerprint, p.Fingerprint, boolInt(dry), p.Status, p.AwaitingSince, nudge,
		summary, now(), boolInt(p.Close != ""))
	if err != nil {
		return fmt.Errorf("finish triage: %w", err)
	}

	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}

	return 0
}
