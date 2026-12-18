package triage

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mark3labs/bonnie"
	"github.com/mark3labs/bonnie/runtime"
	kit "github.com/mark3labs/kit/pkg/kit"
)

var (
	errDispatch     = errors.New("triage: expected a poll-prs schedule dispatch")
	errTarget       = errors.New("invalid triage target")
	errPlanChanged  = errors.New("triage: target or policy changed since planning")
	errExpectedOpen = errors.New("triage: expected open PR")
)

// NewWorker retains BONNIE's scheduling and durable sessions without a chat
// model, tools or a prompt interpreter. Only poll dispatches may run triage.
func (s *Settings) NewWorker(session *runtime.Session) *Worker {
	return &Worker{settings: s, session: session, decide: kit.Decide}
}

// Worker executes one scheduled dispatch without a conversational model.
type Worker struct {
	settings *Settings
	session  *runtime.Session
	decide   runtime.Decider
}

// Close leaves the shared store and provider session to their owners.
func (*Worker) Close() error { return nil }

// InjectSteer ignores unsolicited input: only a scheduled plan can authorize actions.
func (*Worker) InjectSteer(string) {}

// PromptResult plans and executes the scheduled repository and PR number.
func (w *Worker) PromptResult(ctx context.Context, target string) (*kit.TurnResult, error) {
	if t := w.session.CurrentTrigger(); t == nil || t.ScheduleName != ScheduleName {
		return nil, errDispatch
	}

	repo, n, err := parseTarget(target)
	if err != nil {
		return nil, err
	}

	settings := w.settings
	runID := w.session.RunID()
	decide := w.journalDecider(settings.DecisionModel)

	p, err := inspect(ctx, settings, runID, repo, n, decide)
	if err != nil {
		return nil, err
	}

	summary, err := settings.Execute(ctx, runID, p)
	if err != nil {
		return nil, err
	}
	// Only the result is a conversation message. On interrupted dispatches
	// StartRetry re-delivers the original target and we resume the saved plan.
	var msg kit.LLMMessage

	msg.Role = "assistant"
	msg.Content = []kit.LLMMessagePart{kit.LLMTextPart{Text: summary, ProviderOptions: nil}}

	_, err = w.session.AppendMessage(msg)
	if err != nil {
		return nil, fmt.Errorf("triage: journal summary: %w", err)
	}

	result := new(kit.TurnResult)
	result.Response = summary

	return result, nil
}

func parseTarget(target string) (string, int, error) {
	repo, number, ok := strings.Cut(target, "#")

	n, err := strconv.Atoi(number)
	if !ok || repo == "" || err != nil || n <= 0 {
		return "", 0, fmt.Errorf("%w %q", errTarget, target)
	}

	return repo, n, nil
}

func (w *Worker) journalDecider(model string) DecideFunc {
	return func(ctx context.Context, req bonnie.DecisionRequest) (*kit.DecisionResult, error) {
		var call runtime.DecisionCall

		call.Key = req.Key
		call.Request = kit.DecisionRequest{
			Model: model, State: req.State,
			Questions: req.Questions, ProviderOptions: req.ProviderOptions,
		}

		return w.session.Decide(ctx, w.decide, call)
	}
}

func inspect(ctx context.Context, s *Settings, runID, repo string, n int, decide DecideFunc) (*Plan, error) {
	c, err := s.watched(repo)
	if err != nil {
		return nil, err
	}

	st, err := OpenStore(ctx, s)
	if err != nil {
		return nil, err
	}

	saved, err := st.Plan(ctx, runID)
	if err != nil {
		return nil, err
	}

	if saved != nil {
		if saved.Repo != c.Repo || saved.Number != n ||
			saved.Policy != policyDigest(c) || saved.DecisionModel != s.DecisionModel {
			return nil, errPlanChanged
		}

		return saved, nil
	}

	return st.planPR(ctx, c, runID, n, s.DecisionModel, decide)
}

func (st *Store) planPR(
	ctx context.Context, c *Config, runID string, n int, model string, decide DecideFunc,
) (*Plan, error) {
	g, err := ClientFor(c)
	if err != nil {
		return nil, err
	}

	snap, err := Fetch(ctx, c, g, n)
	if err != nil {
		return nil, err
	}

	if snap.PR.State != prOpen || snap.PR.Number != n {
		return nil, fmt.Errorf("%w %s#%d", errExpectedOpen, c.Repo, n)
	}

	row, err := st.PR(ctx, c.Repo, n)
	if err != nil {
		return nil, err
	}

	if row.Status == RoleAwaitingAuthor {
		snap.PrevAwaitingSince, _ = time.Parse(time.RFC3339, row.AwaitingSince)
	}

	p, err := Analyze(ctx, c, snap, st.CachedDecide(model, decide), "inspect")
	if err != nil {
		return nil, err
	}

	p.Policy = policyDigest(c)
	p.DecisionModel = model

	return p, st.SavePlan(ctx, runID, p)
}
