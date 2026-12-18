package triage

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestFingerprintEditsAndPolicy(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	s := snapshot(nil)
	s.IssueComments = []Comment{planComment(1, "", "hello", time.Time{}), planComment(2, "", "hi", time.Time{})}
	s.ReviewComments = []Comment{planComment(3, "", "change this", time.Time{})}
	s.Reviews = make([]Review, 1)
	s.Reviews[0].ID, s.Reviews[0].State = 4, "APPROVED"
	s.Graph.Threads = []Thread{
		thread(t, `{"path":"x.go","comments":{"nodes":[{"author":{"login":"alice"},"body":"hi"}]}}`),
	}
	s.PendingRuns = make([]WorkflowRun, 2)
	s.PendingRuns[0].ID, s.PendingRuns[1].ID = 42, 43
	base := s.Fingerprint(c)
	s.IssueComments[0], s.IssueComments[1] = s.IssueComments[1], s.IssueComments[0]
	s.PendingRuns[0], s.PendingRuns[1] = s.PendingRuns[1], s.PendingRuns[0]
	c.MaxPRsPerPoll++

	c.DryRun = !c.DryRun
	if s.Fingerprint(c) != base {
		t.Fatal("ordering or execution settings changed fingerprint")
	}

	for _, tc := range []struct {
		name   string
		change func()
	}{
		{"issue comment", func() { s.IssueComments[0].Body += "!" }},
		{"inline comment", func() { s.ReviewComments[0].Body += "!" }},
		{"review body", func() { s.Reviews[0].Body = "thanks" }},
		{"review dismissal", func() { s.Reviews[0].State = "DISMISSED" }},
		{"thread resolved", func() { s.Graph.Threads[0].IsResolved = true }},
		{"thread outdated", func() { s.Graph.Threads[0].IsOutdated = true }},
		{"issue state", func() { s.Graph.ClosingIssues[0].State = "CLOSED" }},
		{"unlinked issue", func() { s.Graph.ClosingIssues = nil }},
		{"replacement run", func() { s.PendingRuns[0].ID++ }},
		{"policy", func() { c.CI.AutoApprove = !c.CI.AutoApprove }},
	} {
		tc.change()

		next := s.Fingerprint(c)
		if next == base {
			t.Errorf("%s did not change fingerprint", tc.name)
		}

		base = next
	}
}

type pollTransport func(*http.Request) (*http.Response, error)

func (f pollTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type livePollInputs struct {
	transport              http.RoundTripper
	reads, bulk, perHead   int
	graph, runs, truncated string
}

func (live *livePollInputs) RoundTrip(r *http.Request) (*http.Response, error) {
	var body string

	switch {
	case strings.HasSuffix(r.URL.Path, "/comments"), strings.HasSuffix(r.URL.Path, "/reviews"):
		live.reads++
	case r.URL.Path == "/graphql":
		body = live.graph
	case strings.HasSuffix(r.URL.Path, "/actions/runs"):
		if r.URL.Query().Get("head_sha") == "" {
			live.bulk++
			if live.truncated != "" {
				body = live.truncated
			}
		} else {
			live.perHead++
		}

		if body == "" {
			body = live.runs
		}
	}

	if body != "" {
		return githubJSON(body), nil
	}

	resp, err := live.transport.RoundTrip(r)
	if err != nil {
		return nil, fmt.Errorf("poll test request: %w", err)
	}

	return resp, nil
}

func (live *livePollInputs) checkQuietPR(t *testing.T) {
	t.Helper()

	if live.reads != 0 || live.bulk != 4 || live.perHead != 0 {
		t.Fatalf("quiet PR: %d comment/review reads, %d bulk and %d per-head queries", live.reads, live.bulk, live.perHead)
	}
}

func pollFixture(t *testing.T, c *Config) (*livePollInputs, func(int), func()) {
	t.Helper()

	ctx := context.Background()
	settings := new(Settings)
	settings.Repos = []*Config{c}
	install(t, settings, newFakeGitHub(t, c.Repo))

	st, err := OpenStore(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}

	g, err := ClientFor(c)
	if err != nil {
		t.Fatal(err)
	}

	live := new(livePollInputs)
	live.transport = g.http.Transport
	g.http.Transport = live
	poll := func(want int) {
		t.Helper()

		ds, err := prepareRepo(ctx, c, st)
		if err != nil || len(ds) != want {
			t.Fatalf("got %v, %v; want %d dispatches", ds, err, want)
		}
	}
	finish := func() {
		t.Helper()

		s, err := Fetch(ctx, c, g, 1)
		if err != nil {
			t.Fatal(err)
		}

		p := new(Plan)
		p.Repo, p.Number, p.Fingerprint = c.Repo, 1, s.Fingerprint(c)

		err = st.FinishTriage(ctx, p, "", c.DryRun, false)
		if err != nil {
			t.Fatal(err)
		}
	}

	return live, poll, finish
}

func TestPollRefreshesLiveInputs(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	live, poll, finish := pollFixture(t, c)
	poll(1)
	finish()

	live.reads, live.bulk, live.perHead = 0, 0, 0

	poll(0)

	live.graph = `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[{"path":"x.go"}]}}}}}`

	poll(1)

	live.runs = `{"workflow_runs":[{"id":22,"head_sha":"other"}]}`
	live.graph = ""

	poll(0)

	live.runs = `{"workflow_runs":[{"id":22,"head_sha":"abc123"}]}`

	poll(1)
	live.checkQuietPR(t)
	finish()
	poll(0)

	live.perHead = 0
	live.truncated = `{"total_count":101,"workflow_runs":[]}`

	poll(0)

	if live.perHead != 1 {
		t.Fatalf("truncated approval list: got %d per-head requests, want 1", live.perHead)
	}

	live.truncated = ""

	c.ReviewBots = append(c.ReviewBots, "new[bot]")

	poll(1)
	finish()
	poll(0)
}
