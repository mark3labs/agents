package triage

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/mark3labs/bonnie/schedule"
)

// ScheduleName is the poll schedule's name.
const ScheduleName = "poll-prs"

// Prepare is the poll schedule's Prepare callback. For each watched
// repository it reads the open PRs, compares each with the store, and
// dispatches one triage run per PR whose fingerprint changed since its last
// finished triage, or whose nudge is due. It only reads GitHub and writes
// the store, so a repeated call is safe.
//
// A repository that cannot be polled does not hold up the others: its error
// is logged and the rest are dispatched. The poll fails only when it has
// nothing to dispatch, so the error shows in the schedule's history.
func (s *Settings) Prepare(ctx context.Context, _ schedule.Fire) ([]schedule.Dispatch, error) {
	st, err := OpenStore(ctx, s)
	if err != nil {
		return nil, err
	}

	var (
		out    []schedule.Dispatch
		failed []error
	)

	for _, c := range s.Repos {
		ds, err := prepareRepo(ctx, c, st)

		if ctx.Err() != nil {
			return nil, fmt.Errorf("poll canceled: %w", ctx.Err())
		}

		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", c.Repo, err))

			continue
		}

		out = append(out, ds...)
	}

	if len(out) == 0 {
		return nil, errors.Join(failed...)
	}

	for _, err := range failed {
		log.Printf("triage: poll: %v", err)
	}

	return out, nil
}

// prepareRepo is one repository's part of a poll.
//
// Cache comment and review lists, but refresh checks, conflicts, review
// threads, linked issues and pending approvals even on quiet PRs.
func prepareRepo(ctx context.Context, c *Config, st *Store) ([]schedule.Dispatch, error) {
	g, err := ClientFor(c)
	if err != nil {
		return nil, err
	}

	self, err := g.Self(ctx)
	if err != nil {
		return nil, err
	}

	prs, err := g.OpenPRs(ctx)
	if err != nil {
		return nil, fmt.Errorf("triage: list PRs: %w", err)
	}

	var pending map[string][]WorkflowRun
	if len(prs) > 0 {
		pending, err = pendingByHead(ctx, g)
		if err != nil {
			return nil, fmt.Errorf("triage: pending approvals: %w", err)
		}
	}

	poll := repoPoll{config: c, store: st, github: g, self: self, pending: pending}
	open := make(map[int]bool, len(prs))

	var work []duePR

	for _, pr := range prs {
		open[pr.Number] = true

		reason, err := poll.reason(ctx, pr.Number)
		if err != nil {
			return nil, err
		}

		if reason != "" {
			work = append(work, duePR{pr, reason})
		}
	}

	err = st.markMissingClosed(ctx, c.Repo, open)
	if err != nil {
		return nil, err
	}

	return dispatchPRs(c, work), nil
}

type repoPoll struct {
	config  *Config
	store   *Store
	github  *GitHub
	self    string
	pending map[string][]WorkflowRun
}

type duePR struct {
	pr     PR
	reason string
}

func (p repoPoll) reason(ctx context.Context, number int) (string, error) {
	c, st, g, self := p.config, p.store, p.github, p.self

	row, err := st.PR(ctx, c.Repo, number)
	if err != nil {
		return "", err
	}

	full, err := g.GetPR(ctx, number)
	if err != nil {
		return "", fmt.Errorf("triage: PR #%d: %w", number, err)
	}

	updated := full.UpdatedAt.UTC().Format(time.RFC3339Nano)
	fp := row.Fingerprint

	key, _, _ := strings.Cut(fp, ":")
	if updated != row.UpdatedAt || key != activityKey(c, self, full) {
		fp, err = lightFingerprint(ctx, c, g, self, full)
		if err != nil {
			return "", fmt.Errorf("triage: PR #%d: %w", number, err)
		}

		err = st.Observe(ctx, c.Repo, number, updated, fp)
		if err != nil {
			return "", err
		}
	}

	combined, err := p.liveKey(ctx, full, fp)
	if err != nil {
		return "", err
	}

	return dueReason(c, row, combined), nil
}

func (p repoPoll) liveKey(ctx context.Context, full *PR, fp string) (string, error) {
	g, pending := p.github, p.pending

	var (
		err  error
		live Snapshot
	)

	live.PendingRuns = pending[full.Head.SHA]
	if pending == nil && full.Head.SHA != "" {
		live.PendingRuns, err = g.PendingApprovalRuns(ctx, full.Head.SHA)
		if err != nil {
			return "", fmt.Errorf("triage: PR #%d approvals: %w", full.Number, err)
		}
	}

	live.Graph, err = g.Graph(ctx, full.Number)
	if err != nil {
		return "", fmt.Errorf("triage: PR #%d graph: %w", full.Number, err)
	}

	live.Merge, err = FetchMergeState(ctx, g, full)
	if err != nil {
		return "", fmt.Errorf("triage: PR #%d checks: %w", full.Number, err)
	}

	return live.combinedFingerprint(p.config, fp), nil
}

func dueReason(c *Config, row PRState, combined string) string {
	switch {
	case row.TriagedFingerprint == "":
		return "new pull request"
	case combined != row.TriagedFingerprint:
		return "PR activity, policy or CI state changed since the last triage"
	case row.TriagedDry && !c.DryRun:
		return "last triage was a dry run"
	case nudgeDue(c, row):
		return "the author has not responded; a nudge is due"
	default:
		return ""
	}
}

func (st *Store) markMissingClosed(ctx context.Context, repo string, open map[int]bool) error {
	known, err := st.OpenNumbers(ctx, repo)
	if err != nil {
		return err
	}

	for n := range known {
		if !open[n] {
			err = st.MarkClosed(ctx, repo, n)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func dispatchPRs(c *Config, work []duePR) []schedule.Dispatch {
	const maxTitleLength = 80
	// Oldest first, so a backlog drains in order.
	sort.Slice(work, func(i, j int) bool { return work[i].pr.Number < work[j].pr.Number })

	if len(work) > c.MaxPRsPerPoll {
		work = work[:c.MaxPRsPerPoll]
	}

	out := make([]schedule.Dispatch, len(work))
	for i, w := range work {
		d := &out[i]
		d.Key = fmt.Sprintf("%s#%d", c.Repo, w.pr.Number)
		d.Input.Title = fmt.Sprintf("Triage %s: %s", d.Key, truncate(w.pr.Title, maxTitleLength))
		d.Input.Text = d.Key
		d.Input.Context = []string{"Why this PR is up for triage: " + w.reason + "."}
	}

	return out
}

// pendingByHead normally costs one request per repository. If the result
// is truncated, return nil to use the same per-head query as Fetch instead.
func pendingByHead(ctx context.Context, g *GitHub) (map[string][]WorkflowRun, error) {
	var resp struct {
		Total int           `json:"total_count"`
		Runs  []WorkflowRun `json:"workflow_runs"`
	}

	h, err := g.do(ctx, "GET", g.repoPath("/actions/runs?status=action_required&per_page=100"), nil, &resp)
	if err != nil {
		return nil, err
	}

	var byHead map[string][]WorkflowRun
	if resp.Total <= len(resp.Runs) && nextLink(h.Get("Link")) == "" {
		byHead = make(map[string][]WorkflowRun)
		for _, run := range resp.Runs {
			byHead[run.HeadSHA] = append(byHead[run.HeadSHA], run)
		}
	}

	return byHead, nil
}

func lightFingerprint(ctx context.Context, c *Config, g *GitHub, self string, pr *PR) (string, error) {
	ic, err := g.IssueComments(ctx, pr.Number)
	if err != nil {
		return "", err
	}

	rc, err := g.ReviewComments(ctx, pr.Number)
	if err != nil {
		return "", err
	}

	rv, err := g.Reviews(ctx, pr.Number)
	if err != nil {
		return "", err
	}

	return Fingerprint(c, self, pr, append(ic, rc...), rv), nil
}

func nudgeDue(c *Config, row PRState) bool {
	days := c.AwaitingAuthor.NudgeAfterDays
	if days <= 0 || row.Status != RoleAwaitingAuthor || row.AwaitingSince == "" {
		return false
	}

	since, err := time.Parse(time.RFC3339, row.AwaitingSince)
	if err != nil || time.Since(since) < time.Duration(days)*24*time.Hour {
		return false
	}

	return row.LastNudge == "" || row.LastNudge < row.AwaitingSince
}
