package triage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

var errLostResponse = errors.New("lost response")

func executionFixture(t *testing.T, dry bool) (*Settings, *Store, *GitHub, *Plan) {
	t.Helper()

	ctx := context.Background()
	c := testConfig(t)
	c.DryRun = dry
	s := new(Settings)
	s.Repos = []*Config{c}
	install(t, s, newFakeGitHub(t, c.Repo))

	st, err := OpenStore(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}

	g, err := ClientFor(c)
	if err != nil {
		t.Fatal(err)
	}

	g.labelsOK = true // Repository label creation is covered by TestPollAndTriageAcrossRepos.

	snap, err := Fetch(ctx, c, g, 1)
	if err != nil {
		t.Fatal(err)
	}

	p := new(Plan)
	p.Repo, p.Number, p.Author, p.HeadSHA = c.Repo, 1, fixtureAlice, snap.PR.Head.SHA
	p.Type, p.DryRun, p.Fingerprint = fixtureBug, dry, snap.Fingerprint(c)

	return s, st, g, p
}

func TestExecuteDryRun(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s, st, g, p := executionFixture(t, true)
	p.Nudge = true
	p.DuplicateOf = []int{42}
	p.DuplicateComment = "See #42.\n\n" + MarkerDuplicate

	err := st.SavePlan(ctx, "run", p)
	if err != nil {
		t.Fatal(err)
	}

	_, err = s.Finish(ctx, "run", 1, "premature")
	if err == nil {
		t.Fatal("finished without labels or comments")
	}

	base := g.http.Transport
	g.http.Transport = pollTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatalf("unexpected write: %s %s", r.Method, r.URL)
		}

		return base.RoundTrip(r)
	})

	summary, err := s.Execute(ctx, "run", p)
	if err != nil || !strings.Contains(summary, "DRY RUN") {
		t.Fatalf("summary %q, err %v", summary, err)
	}

	assertDryRunRecorded(t, st, p, summary)
}

func assertDryRunRecorded(t *testing.T, st *Store, p *Plan, summary string) {
	t.Helper()
	ctx := t.Context()

	actions, err := st.Actions(ctx, "run")
	if err != nil {
		t.Fatal(err)
	}

	for _, kind := range append(p.Required(), ActionFinish) {
		if !actions[kind] {
			t.Errorf("missing %s", kind)
		}
	}

	row, err := st.PR(ctx, p.Repo, p.Number)
	if err != nil || row.Summary != summary || !row.TriagedDry {
		t.Fatalf("row %+v, %v", row, err)
	}
}

func TestExecuteRejectsInvalidPlan(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s, st, g, p := executionFixture(t, false)
	g.http.Transport = pollTransport(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected request: %s", r.URL)

		return nil, http.ErrNotSupported
	})

	_, err := s.Execute(ctx, "run", p)
	if err == nil {
		t.Fatal("missing saved plan accepted")
	}

	err = st.SavePlan(ctx, "run", p)
	if err != nil {
		t.Fatal(err)
	}

	p.Nudge = true

	_, err = s.Execute(ctx, "run", p)
	if err == nil {
		t.Fatal("changed plan accepted")
	}

	p.Areas = []string{p.Type}

	err = st.SavePlan(ctx, "run", p)
	if err == nil {
		t.Fatal("overwrote a saved plan")
	}

	err = st.SavePlan(ctx, "invalid", p)
	if err != nil {
		t.Fatal(err)
	}

	_, err = s.Execute(ctx, "invalid", p)
	if err == nil {
		t.Fatal("type accepted as area")
	}
}

func githubJSON(body string) *http.Response {
	resp := new(http.Response)
	resp.StatusCode = http.StatusOK
	resp.Body = io.NopCloser(strings.NewReader(body))

	return resp
}

func TestExecuteRetriesLostCommentResponse(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s, st, g, p := executionFixture(t, false)
	p.Nudge = true
	p.AwaitingSince = "2026-01-02T00:00:00Z"
	p.CI.Conflict, p.CI.CI, p.CI.Failing = true, CIFailure, []string{fixtureLint, "test"}
	p.DuplicateComment = "Possible duplicate of #3.\n\n" + MarkerDuplicate
	p.DuplicateOf = []int{3}

	err := st.SavePlan(ctx, "run", p)
	if err != nil {
		t.Fatal(err)
	}

	log := simulateLostCommentResponse(t, g)

	_, err = s.Execute(ctx, "run", p)
	if err == nil {
		t.Fatal("lost response not reported")
	}

	acts, err := st.Actions(ctx, "run")
	if err != nil || len(acts) != 1 || !acts[ActionLabels] {
		t.Fatalf("after failure: %v, %v", acts, err)
	}

	summary, err := s.Execute(ctx, "run", p)
	if err != nil {
		t.Fatal(err)
	}

	again, err := s.Execute(ctx, "run", p)
	if err != nil || again != summary {
		t.Fatalf("retry: %s, %v", again, err)
	}

	assertRetriedComments(t, log, p)
}

type commentLog struct {
	labels   int
	messages []string
}

func simulateLostCommentResponse(t *testing.T, g *GitHub) *commentLog {
	t.Helper()

	base := g.http.Transport
	log := new(commentLog)
	g.http.Transport = pollTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/labels") {
			log.labels++
		}

		if !strings.HasSuffix(r.URL.Path, "/issues/1/comments") {
			return base.RoundTrip(r)
		}

		if r.Method == http.MethodGet {
			comments := `[{"user":{"login":"triage-bot"},"body":"` + MarkerNudge + `","created_at":"2026-01-01T00:00:00Z"},` +
				`{"user":{"login":"alice"},"body":"` + MarkerNudge + `","created_at":"2026-01-03T00:00:00Z"}`
			if len(log.messages) > 0 {
				comments += `,{"user":{"login":"triage-bot"},"body":"` + MarkerNudge + `","created_at":"2026-01-03T00:00:00Z"}`
			}

			return githubJSON(comments + "]"), nil
		}

		log.messages = append(log.messages, postedComment(t, r))
		if len(log.messages) == 1 {
			return nil, errLostResponse
		}

		return githubJSON("{}"), nil
	})

	return log
}

func postedComment(t *testing.T, r *http.Request) string {
	t.Helper()

	var post struct {
		Body string `json:"body"`
	}

	err := json.NewDecoder(r.Body).Decode(&post)
	if err != nil {
		t.Fatal(err)
	}

	return post.Body
}

func assertRetriedComments(t *testing.T, log *commentLog, p *Plan) {
	t.Helper()

	labels, messages := log.labels, log.messages
	if labels != 1 || len(messages) != 2 || messages[1] != p.DuplicateComment {
		t.Fatalf("labels=%d comments=%q", labels, messages)
	}

	for _, want := range []string{"@alice", "merge conflicts", "lint", "test", MarkerNudge} {
		if strings.Count(messages[0], want) != 1 {
			t.Errorf("expected %q once in %q", want, messages[0])
		}
	}
}

const linkedIssueCase = "linked issue"

func TestExecuteCloseRevalidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []string{linkedIssueCase, "new head after comment", "lost close response"} {
		t.Run(tc, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			s, st, g, p := executionFixture(t, false)

			p.Close = ClosePromotional
			if tc == linkedIssueCase {
				p.Close = CloseNoLinkedIssue
			}

			p.CloseComment = "Closing."

			err := st.SavePlan(ctx, "run", p)
			if err != nil {
				t.Fatal(err)
			}

			var writes []string

			simulateCloseRequests(t, g, tc, &writes)
			assertFailedClose(t, s, st, p)

			var want []string
			if tc != linkedIssueCase {
				want = append(want, p.CloseComment+"\n\n"+MarkerClosePromotional)
			}

			if tc == "lost close response" {
				_, err = s.Execute(ctx, "run", p)
				if err != nil {
					t.Fatal(err)
				}

				want = append(want, "close")
			}

			if !slices.Equal(writes, want) {
				t.Fatalf("got %q, want %q", writes, want)
			}
		})
	}
}

func assertFailedClose(t *testing.T, s *Settings, st *Store, p *Plan) {
	t.Helper()
	ctx := t.Context()

	_, err := s.Execute(ctx, "run", p)
	if err == nil {
		t.Fatal("expected failure")
	}

	acts, err := st.Actions(ctx, "run")
	if err != nil || acts[ActionClose] || acts[ActionFinish] {
		t.Fatalf("recorded failed close: %v %v", acts, err)
	}
}

func simulateCloseRequests(t *testing.T, g *GitHub, tc string, writes *[]string) {
	t.Helper()

	base := g.http.Transport

	var posted, closed bool

	g.http.Transport = pollTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/issues/1/comments") && r.Method == http.MethodPost:
			posted = true

			*writes = append(*writes, postedComment(t, r))
		case strings.HasSuffix(r.URL.Path, "/issues/1/comments") && posted:
			return githubJSON(`[{"user":{"login":"triage-bot"},"body":"` + MarkerClosePromotional + `"}]`), nil
		case r.Method == http.MethodPatch:
			*writes = append(*writes, "close")
			closed = true

			return nil, errLostResponse
		case strings.HasSuffix(r.URL.Path, "/pulls/1"):
			if closed {
				return githubJSON(`{"number":1,"state":"closed","head":{"sha":"abc123"}}`), nil
			}

			if posted && tc == "new head after comment" {
				return githubJSON(`{"number":1,"state":"open","head":{"sha":"new"}}`), nil
			}
		}

		return base.RoundTrip(r)
	})
}

func TestExecuteLabelsAndCI(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s, st, g, p := executionFixture(t, false)
	c := configureAreaLabels(s, p.Repo)
	p.Areas = []string{"area: api"}
	p.ApproveRuns = []int64{10, 11, 12}
	p.PendingRuns = p.ApproveRuns

	err := st.SavePlan(ctx, "run", p)
	if err != nil {
		t.Fatal(err)
	}

	var writes []string

	g.http.Transport = pollTransport(func(r *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(r.URL.Path, "/repos/"+p.Repo)
		switch path {
		case "/pulls/1":
			return githubJSON(`{"number":1,"state":"open","head":{"sha":"abc123"},` +
				`"labels":[{"name":"type: chore"},{"name":"manual"},{"name":"area: old"},{"name":"` +
				c.RoleLabel(RoleDuplicate) + `"}]}`), nil
		case "/actions/runs/10":
			return githubJSON(`{"id":10,"head_sha":"abc123","status":"action_required"}`), nil
		case "/actions/runs/11":
			return githubJSON(`{"id":11,"head_sha":"old","status":"action_required"}`), nil
		case "/actions/runs/12":
			return githubJSON(`{"id":12,"head_sha":"abc123","status":"completed"}`), nil
		case "/issues/1/labels":
			var post struct {
				Labels []string `json:"labels"`
			}

			err := json.NewDecoder(r.Body).Decode(&post)
			if err != nil {
				t.Fatal(err)
			}

			path += " " + strings.Join(post.Labels, ",")
		}

		writes = append(writes, r.Method+" "+path)

		return githubJSON("{}"), nil
	})

	_, err = s.Execute(ctx, "run", p)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"POST /issues/1/labels type: bug,area: api",
		"DELETE /issues/1/labels/type: chore",
		"POST /actions/runs/10/approve",
	}
	if !slices.Equal(writes, want) {
		t.Fatalf("got %q, want %q", writes, want)
	}
}

func configureAreaLabels(settings *Settings, repo string) *Config {
	c, _ := settings.Repo(repo)
	for _, name := range []string{"area: old", "area: api"} {
		c.byName[name] = Label{Name: name, Group: GroupArea, Role: "", Description: "", Color: "", Paths: nil}
	}

	return c
}
