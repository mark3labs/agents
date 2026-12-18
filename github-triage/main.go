// Command github-triage schedules deterministic PR triage runs.
package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"sync"

	"github-triage/internal/triage"

	"github.com/mark3labs/bonnie"
	"github.com/mark3labs/bonnie/runtime"
	"github.com/mark3labs/bonnie/schedule"
)

var errNotLoopback = errors.New("schedule triggers are accepted from loopback only")

func main() {
	// The cron and decision model come from triage.yaml. A config that does not load
	// yet still lets the binary start and print help; the first poll reports
	// the error. BONNIE has not read .env yet,
	// so its overrides must apply on the later, cached read.
	cron, decisionModel := triage.DefaultPollCron, triage.DefaultDecisionModel

	initial, err := triage.Load(triage.ConfigPath())
	if err == nil {
		cron, decisionModel = initial.PollCron, initial.DecisionModel
	}

	settings := sync.OnceValues(func() (*triage.Settings, error) { return triage.Load(triage.ConfigPath()) })

	var poll schedule.Definition

	poll.Name, poll.Cron, poll.Revision = triage.ScheduleName, cron, "4"
	poll.CatchUp, poll.Overlap = "latest", "skip"
	poll.Prepare = func(ctx context.Context, fire schedule.Fire) ([]schedule.Dispatch, error) {
		s, err := settings()
		if err != nil {
			return nil, err
		}

		return s.Prepare(ctx, fire)
	}
	opts := []bonnie.Option{
		bonnie.WithAgentFactory(func(_ context.Context, session *runtime.Session) (runtime.Agent, error) {
			s, err := settings()
			if err != nil {
				return nil, err
			}

			return s.NewWorker(session), nil
		}),
		bonnie.WithChatCommand(false),
		bonnie.WithDecisionModel(decisionModel),

		bonnie.WithSchedule(poll),
	}

	if os.Getenv("TRIAGE_HTTP_API") == "true" {
		// For local work: `bonnie dev` and `schedules` need the API.
		// `schedules trigger poll-prs` from this machine runs a poll now;
		// remote callers are refused.
		opts = append(opts, bonnie.WithScheduleTriggerAuthorizer(func(r *http.Request) error {
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if ip := net.ParseIP(host); err == nil && ip != nil && ip.IsLoopback() {
				return nil
			}

			return errNotLoopback
		}))
	} else {
		// No HTTP API by default: the agent only polls GitHub, so nothing
		// needs to reach it. The schedule clock still runs, and `runs` still
		// reads the journal directly.
		opts = append(opts, bonnie.WithHTTPListenerDisabled())
	}

	bonnie.New(opts...).Serve()
}
