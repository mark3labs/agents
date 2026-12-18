package triage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var errInvalidPlan = errors.New("triage: invalid plan")

// Execute carries out an already saved plan. A run ID belongs to one plan;
// retries resume at the first unrecorded action, including after a crash
// between the last GitHub write and Finish.
func (s *Settings) Execute(ctx context.Context, runID string, p *Plan) (string, error) {
	if p == nil || runID == "" || p.Number <= 0 || p.HeadSHA == "" {
		return "", fmt.Errorf("%w: missing run or incomplete plan", errInvalidPlan)
	}

	rc, err := s.open(ctx, runID, p.Number)
	if err != nil {
		return "", err
	}

	err = rc.matchPlan(p)
	if err != nil {
		return "", err
	}

	return rc.execute(ctx, runID, s)
}

func (rc *runCtx) matchPlan(p *Plan) error {
	// Compare the persisted representation (e.g. CI.FailedAt is transient).
	supplied, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("encode supplied plan: %w", err)
	}

	saved, err := json.Marshal(rc.plan)
	if err != nil {
		return fmt.Errorf("encode stored plan: %w", err)
	}

	if !bytes.Equal(saved, supplied) {
		return fmt.Errorf("%w: plan differs from saved plan", errInvalidPlan)
	}

	return nil
}

func (rc *runCtx) execute(ctx context.Context, runID string, s *Settings) (string, error) {
	p := rc.plan

	err := rc.validate()
	if err != nil {
		return "", err
	}

	acts, err := rc.st.Actions(ctx, runID)
	if err != nil {
		return "", err
	}

	summary := planSummary(p)
	if acts[ActionFinish] {
		return summary, nil
	}

	for _, kind := range p.Required() {
		if acts[kind] {
			continue
		}

		detail, err := rc.perform(ctx, kind)
		if err != nil {
			return "", fmt.Errorf("triage: %s: %w", kind, err)
		}

		err = rc.st.RecordAction(ctx, runID, kind, detail, p.DryRun)
		if err != nil {
			return "", err
		}
	}

	return s.Finish(ctx, runID, p.Number, summary)
}

func (p *Plan) validateClosure() error {
	if p.Close != "" {
		if p.Close != ClosePromotional && p.Close != CloseNoLinkedIssue {
			return fmt.Errorf("%w: unknown close reason %q", errInvalidPlan, p.Close)
		}

		if p.Exempt != "" || strings.TrimSpace(p.CloseComment) == "" || p.Nudge ||
			len(p.ApproveRuns) != 0 || p.DuplicateComment != "" {
			return fmt.Errorf("%w: invalid close plan", errInvalidPlan)
		}
	}

	return nil
}

func (rc *runCtx) validateLabels() error {
	c, p := rc.c, rc.plan
	if l, ok := c.Label(p.Type); !ok || l.Group != GroupType {
		return fmt.Errorf("%w: %q is not a type label", errInvalidPlan, p.Type)
	}

	for _, a := range p.Areas {
		if l, ok := c.Label(a); !ok || l.Group != GroupArea {
			return fmt.Errorf("%w: %q is not an area label", errInvalidPlan, a)
		}
	}

	for _, h := range p.HostLabels {
		if l, ok := c.Label(h); !ok || l.Role == "" {
			return fmt.Errorf("%w: %q is not a policy label", errInvalidPlan, h)
		}
	}

	return nil
}

func (rc *runCtx) validate() error {
	err := rc.validateLabels()
	if err != nil {
		return err
	}

	c, p := rc.c, rc.plan

	err = p.validateClosure()
	if err != nil {
		return err
	}

	if len(p.ApproveRuns) > 0 && !c.CI.AutoApprove {
		return fmt.Errorf("%w: CI auto-approval disabled", errInvalidPlan)
	}

	if p.Nudge && p.Author == "" {
		return fmt.Errorf("%w: missing nudge recipient", errInvalidPlan)
	}

	return nil
}

func (rc *runCtx) perform(ctx context.Context, kind string) (string, error) {
	p := rc.plan

	switch kind {
	case ActionLabels:
		return rc.setLabels(ctx)
	case ActionClose:
		return p.Close, rc.closePR(ctx)
	case ActionApprove:
		return rc.approveCI(ctx)
	case ActionNudge:
		message := nudgeMessage(p)

		return message, rc.commentOnce(ctx, MarkerNudge, message)
	case ActionDupe:
		return fmt.Sprint(p.DuplicateOf), rc.commentOnce(ctx, MarkerDuplicate, p.DuplicateComment)
	default:
		return "", fmt.Errorf("%w: unknown action %q", errInvalidPlan, kind)
	}
}

func nudgeMessage(p *Plan) string {
	var tasks []string
	if p.CI.Conflict {
		tasks = append(tasks, "resolve the merge conflicts")
	}

	if p.CI.CI == CIFailure {
		task := "fix the failing checks"

		if len(p.CI.Failing) > 0 {
			names := strings.Join(p.CI.Failing, ", ")
			if len(names) <= 500 && !strings.ContainsAny(names, "`<>@\r\n") {
				task += " (`" + names + "`)"
			}
		}

		tasks = append(tasks, task)
	}

	if len(tasks) == 0 {
		tasks = append(tasks, "respond to the outstanding review feedback")
	}

	return fmt.Sprintf("Hi @%s, could you please %s when you have a chance? Thanks!",
		p.Author, strings.Join(tasks, " and "))
}

func planSummary(p *Plan) string {
	prefix := ""
	if p.DryRun {
		prefix = "DRY RUN (no GitHub writes): "
	}

	parts := []string{fmt.Sprintf("%s%s#%d: labels %v", prefix, p.Repo, p.Number, plannedLabels(p))}
	if p.Close != "" {
		parts = append(parts, "close: "+p.Close)
	}

	if len(p.ApproveRuns) > 0 {
		parts = append(parts, fmt.Sprintf("CI approval checked for %v", p.ApproveRuns))
	}

	if p.Nudge {
		parts = append(parts, "reminder to @"+p.Author)
	}

	if p.DuplicateComment != "" {
		parts = append(parts, fmt.Sprintf("possible duplicate of %v", p.DuplicateOf))
	}

	const maxPlanSummaryLength = 1980

	return truncate(strings.Join(parts, "; ")+".", maxPlanSummaryLength)
}
