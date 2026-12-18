package triage

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

var errActionRefused = errors.New("triage: action refused")

var errLongConversation = errors.New("cannot verify comment marker on long conversation")

var errUnknownBot = errors.New("cannot identify bot")

type runCtx struct {
	c    *Config
	g    *GitHub
	st   *Store
	plan *Plan
}

func (s *Settings) open(ctx context.Context, runID string, pr int) (*runCtx, error) {
	st, err := OpenStore(ctx, s)
	if err != nil {
		return nil, err
	}

	plan, err := st.Plan(ctx, runID)
	if err != nil {
		return nil, err
	}

	c, err := s.planConfig(plan, pr)
	if err != nil {
		return nil, err
	}

	g, err := ClientFor(c)
	if err != nil {
		return nil, err
	}

	return &runCtx{c: c, g: g, st: st, plan: plan}, nil
}

func (s *Settings) planConfig(plan *Plan, pr int) (*Config, error) {
	if plan == nil {
		return nil, fmt.Errorf("%w: this run has no saved plan", errActionRefused)
	}

	if plan.Number != pr {
		return nil, fmt.Errorf("%w: this run triages PR #%d in %s, not #%d", errActionRefused, plan.Number, plan.Repo, pr)
	}

	c, ok := s.Repo(plan.Repo)
	if !ok {
		return nil, fmt.Errorf("%w: %s is no longer a watched repository", errActionRefused, plan.Repo)
	}

	if (plan.Policy != "" && plan.Policy != policyDigest(c)) ||
		(plan.DecisionModel != "" && plan.DecisionModel != s.DecisionModel) {
		return nil, fmt.Errorf("%w: policy changed since planning", errActionRefused)
	}

	if plan.DryRun != c.DryRun {
		return nil, fmt.Errorf("%w: dry-run setting changed since planning", errActionRefused)
	}

	return c, nil
}

// watched picks the repository a run names. An empty name is the only
// repository, when there is only one.
func (s *Settings) watched(repo string) (*Config, error) {
	if repo == "" && len(s.Repos) == 1 {
		return s.Repos[0], nil
	}

	if c, ok := s.Repo(repo); ok {
		return c, nil
	}

	names := strings.Join(s.Names(), ", ")
	if repo == "" {
		return nil, fmt.Errorf("%w: repo is required; this agent watches %s", errActionRefused, names)
	}

	return nil, fmt.Errorf("%w: %q is not a watched repository; this agent watches %s", errActionRefused, repo, names)
}

func plannedLabels(p *Plan) []string {
	return append(append(slices.Clone(p.HostLabels), p.Type), p.Areas...)
}

func (rc *runCtx) currentPR(ctx context.Context) (*PR, error) {
	p := rc.plan

	cur, err := rc.g.GetPR(ctx, p.Number)
	if err != nil {
		return nil, err
	}

	if cur.Number != p.Number || cur.Head.SHA != p.HeadSHA || cur.State != prOpen {
		return nil, fmt.Errorf("%w: PR #%d is no longer open at %s", errActionRefused, p.Number, p.HeadSHA)
	}

	return cur, nil
}

func (rc *runCtx) setLabels(ctx context.Context) (string, error) {
	c, p := rc.c, rc.plan
	pr, want := p.Number, plannedLabels(p)

	cur, err := rc.currentPR(ctx)
	if err != nil {
		return "", err
	}

	err = rc.checkLabelTarget(ctx, cur)
	if err != nil {
		return "", err
	}

	add, remove := c.labelChanges(cur.LabelNames(), want)
	detail := fmt.Sprintf("add %v, remove %v", add, remove)

	if !c.DryRun {
		err := rc.g.EnsureLabels(ctx, c)
		if err != nil {
			return "", fmt.Errorf("triage: sync labels: %w", err)
		}

		err = rc.g.AddLabels(ctx, pr, add)
		if err != nil {
			return "", err
		}

		for _, r := range remove {
			err := rc.g.RemoveLabel(ctx, pr, r)
			if err != nil {
				return "", err
			}
		}
	}

	return detail, nil
}

func (rc *runCtx) checkLabelTarget(ctx context.Context, cur *PR) error {
	p := rc.plan
	if p.Close != "" {
		err := rc.checkClosePR(ctx, cur)
		if err != nil {
			return err
		}
	}
	// Don't apply a closed-no-issue label after a maintainer linked an issue.
	if p.Close == CloseNoLinkedIssue {
		graph, err := rc.g.Graph(ctx, p.Number)
		if err != nil {
			return err
		}

		err = rc.checkLinkedIssue(ctx, closureSnapshot(cur, graph))
		if err != nil {
			return err
		}
	}

	return nil
}

func (c *Config) labelChanges(have, want []string) ([]string, []string) {
	var add, remove []string

	for _, w := range want {
		if !slices.Contains(have, w) && !slices.Contains(add, w) {
			add = append(add, w)
		}
	}

	for _, h := range have {
		l, ok := c.Label(h)
		// Area labels and the duplicate label are only ever added: a human
		// may have put them on.
		if !ok || !c.Managed(h) || l.Group == GroupArea || l.Role == RoleDuplicate || slices.Contains(want, h) {
			continue
		}

		remove = append(remove, h)
	}

	return add, remove
}

// Check the policy and PR fields before applying a closed label.
func (rc *runCtx) checkClosePR(ctx context.Context, cur *PR) error {
	c, p, g := rc.c, rc.plan, rc.g
	if cur.Draft != p.Draft || c.exemptAuthor(cur) {
		return fmt.Errorf("%w: PR changed or is exempt from closure", errActionRefused)
	}

	for _, label := range cur.LabelNames() {
		if containsFold(c.ExemptLabels, label) {
			return fmt.Errorf("%w: PR now has exempt label %q", errActionRefused, label)
		}
	}

	self, err := g.Self(ctx)
	if err != nil {
		return err
	}

	key, _, _ := strings.Cut(p.Fingerprint, ":")
	if key != activityKey(c, self, cur) {
		return fmt.Errorf("%w: PR or policy changed since planning; refusing to close", errActionRefused)
	}

	return nil
}

func (rc *runCtx) checkLinkedIssue(ctx context.Context, snap *Snapshot) error {
	c, p := rc.c, rc.plan
	if p.Close == CloseNoLinkedIssue {
		if !c.LinkedIssue.Enabled || snap.PR.Draft {
			return fmt.Errorf("%w: linked issue rule no longer applies", errActionRefused)
		}

		var fresh Plan

		err := linkedIssue(ctx, c, snap, &fresh)
		if err != nil {
			return err
		}

		if fresh.Close != p.Close {
			return fmt.Errorf("%w: PR now has a linked issue", errActionRefused)
		}
	}

	return nil
}

// A linked issue can change without a new commit or even a body edit.
// Revalidate before both the public explanation and the closing PATCH.
func (rc *runCtx) checkClose(ctx context.Context, cur *PR) error {
	err := rc.checkClosePR(ctx, cur)
	if err != nil {
		return err
	}

	c, p, g := rc.c, rc.plan, rc.g

	graph, err := g.Graph(ctx, p.Number)
	if err != nil {
		return err
	}

	snap := closureSnapshot(cur, graph)

	err = rc.checkLinkedIssue(ctx, snap)
	if err != nil {
		return err
	}

	self, err := g.Self(ctx)
	if err != nil {
		return err
	}

	activity, err := lightFingerprint(ctx, c, g, self, cur)
	if err != nil {
		return err
	}

	snap.PendingRuns, err = g.PendingApprovalRuns(ctx, p.HeadSHA)
	if err != nil {
		return err
	}

	snap.Merge, err = FetchMergeState(ctx, g, cur)
	if err != nil {
		return err
	}

	if snap.combinedFingerprint(c, activity) != p.Fingerprint {
		return fmt.Errorf("%w: PR activity changed since planning; refusing to close", errActionRefused)
	}

	return nil
}

func (rc *runCtx) closeAlreadyDone(ctx context.Context, cur *PR, marker string) (bool, error) {
	p := rc.plan
	if cur.Number != p.Number || cur.Head.SHA != p.HeadSHA {
		return false, fmt.Errorf("%w: PR head changed since planning", errActionRefused)
	}
	// The PATCH may have succeeded before the action could be recorded.
	if cur.State == "closed" && cur.MergedAt == nil && !p.DryRun {
		posted, err := rc.hasComment(ctx, marker)
		if err != nil {
			return false, err
		}

		if posted {
			return true, nil
		}
	}

	if cur.State != prOpen {
		return false, fmt.Errorf("%w: PR is no longer open", errActionRefused)
	}

	return false, nil
}

func (rc *runCtx) closePR(ctx context.Context) error {
	p := rc.plan

	marker := MarkerClosePromotional
	if p.Close == CloseNoLinkedIssue {
		marker = MarkerCloseNoIssue
	}

	cur, err := rc.g.GetPR(ctx, p.Number)
	if err != nil {
		return err
	}

	done, err := rc.closeAlreadyDone(ctx, cur, marker)
	if done || err != nil {
		return err
	}

	err = rc.checkClose(ctx, cur)
	if err != nil {
		return err
	}

	if p.DryRun {
		return nil
	}

	err = rc.commentOnce(ctx, marker, p.CloseComment)
	if err != nil {
		return err
	}

	return rc.finalizeClose(ctx)
}

func (rc *runCtx) finalizeClose(ctx context.Context) error {
	p := rc.plan

	cur, err := rc.currentPR(ctx)
	if err != nil {
		return err
	}

	err = rc.checkClose(ctx, cur)
	if err != nil {
		return err
	}
	// The fingerprint check takes several requests. Re-read the head and
	// exemption labels immediately before the unconditional PATCH.
	cur, err = rc.currentPR(ctx)
	if err != nil {
		return err
	}

	err = rc.checkClosePR(ctx, cur)
	if err != nil {
		return err
	}

	return rc.g.Close(ctx, p.Number)
}

func (rc *runCtx) approveCI(ctx context.Context) (string, error) {
	c, p := rc.c, rc.plan

	var done []string

	for _, id := range p.ApproveRuns {
		_, err := rc.currentPR(ctx)
		if err != nil {
			return "", err
		}

		run, err := rc.g.GetRun(ctx, id)
		if err != nil {
			return "", err
		}

		if run.ID != id || run.HeadSHA != p.HeadSHA || run.Conclusion != actionRequired && run.Status != actionRequired {
			done = append(done, fmt.Sprintf("%d (%s, skipped: no longer waiting)", id, run.Name))

			continue
		}

		if !c.DryRun {
			err := rc.g.ApproveRun(ctx, id)
			if err != nil {
				return "", err
			}
		}

		done = append(done, fmt.Sprintf("%d (%s)", id, run.Name))
	}

	return strings.Join(done, ", "), nil
}

func (rc *runCtx) hasComment(ctx context.Context, marker string) (bool, error) {
	self, err := rc.g.Self(ctx)
	if err != nil {
		return false, err
	}

	if self == "" {
		return false, errUnknownBot
	}

	comments, err := rc.g.IssueComments(ctx, rc.plan.Number)
	if err != nil {
		return false, err
	}

	var since time.Time
	if marker == MarkerNudge && rc.plan.AwaitingSince != "" {
		since, err = time.Parse(time.RFC3339, rc.plan.AwaitingSince)
		if err != nil {
			return false, fmt.Errorf("parse wait start: %w", err)
		}
	}

	return containsMarker(comments, self, marker, since)
}

func containsMarker(comments []Comment, self, marker string, since time.Time) (bool, error) {
	for _, cm := range comments {
		if strings.EqualFold(cm.User.Login, self) && strings.Contains(cm.Body, marker) && !cm.CreatedAt.Before(since) {
			return true, nil
		}
	}
	// IssueComments reads at most ten pages. Never assume a marker is
	// absent when the conversation might have been truncated.
	const maxIssueComments = 1000
	if len(comments) >= maxIssueComments {
		return false, errLongConversation
	}

	return false, nil
}

func (rc *runCtx) commentOnce(ctx context.Context, marker, body string) error {
	if rc.c.DryRun {
		return nil
	}

	posted, err := rc.hasComment(ctx, marker)
	if err != nil || posted {
		return err
	}

	err = rc.checkCommentTarget(ctx, marker)
	if err != nil {
		return err
	}

	if !strings.Contains(body, marker) {
		body = strings.TrimSpace(body) + "\n\n" + marker
	}

	return rc.g.Comment(ctx, rc.plan.Number, body)
}

// Finish records the triage as done once every required action is recorded.
func (s *Settings) Finish(ctx context.Context, runID string, pr int, summary string) (string, error) {
	rc, err := s.open(ctx, runID, pr)
	if err != nil {
		return "", err
	}

	missing, err := Missing(ctx, rc.st, runID, rc.plan)
	if err != nil {
		return "", err
	}

	if len(missing) > 0 {
		return "", fmt.Errorf("%w: required actions not done yet: %s", errActionRefused, strings.Join(missing, ", "))
	}

	acts, err := rc.st.Actions(ctx, runID)
	if err != nil {
		return "", err
	}

	const maxSummaryLength = 2000

	summary = truncate(strings.TrimSpace(summary), maxSummaryLength)

	err = rc.st.FinishTriage(ctx, rc.plan, summary, rc.c.DryRun, acts[ActionNudge])
	if err != nil {
		return "", err
	}

	err = rc.st.RecordAction(ctx, runID, ActionFinish, summary, rc.c.DryRun)
	if err != nil {
		return "", err
	}

	return summary, nil
}

// Missing returns the plan's required actions that the run has not recorded.
func Missing(ctx context.Context, st *Store, runID string, p *Plan) ([]string, error) {
	acts, err := st.Actions(ctx, runID)
	if err != nil {
		return nil, err
	}

	var out []string

	for _, r := range p.Required() {
		if !acts[r] {
			out = append(out, r)
		}
	}

	return out, nil
}

func (c *Config) exemptAuthor(pr *PR) bool {
	return IsBot(pr.User.Login, pr.User.Type) ||
		containsFold(c.ExemptAuthors, pr.User.Login) ||
		((c.ExemptMaintainers == nil || *c.ExemptMaintainers) &&
			c.IsMaintainer(pr.User.Login, pr.AuthorAssociation))
}

func (rc *runCtx) checkCommentTarget(ctx context.Context, marker string) error {
	cur, err := rc.currentPR(ctx)
	if err != nil {
		return err
	}

	if marker == MarkerNudge && cur.User.Login != rc.plan.Author {
		return fmt.Errorf("%w: PR author changed since planning", errActionRefused)
	}

	if marker == MarkerClosePromotional || marker == MarkerCloseNoIssue {
		err := rc.checkClosePR(ctx, cur)
		if err != nil {
			return err
		}
	}

	return nil
}

func closureSnapshot(pr *PR, graph *PRGraph) *Snapshot {
	s := new(Snapshot)
	s.PR, s.Graph = pr, graph

	return s
}
