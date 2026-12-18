package triage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/bonnie/runtime"
	"github.com/mark3labs/bonnie/schedule"
	kit "github.com/mark3labs/kit/pkg/kit"
)

// twoRepos replaces the shipped file's single repo with a repos list: one
// plain entry, and one that overrides a setting of each shape.
const twoRepos = `repos:
  - acme/widgets
  - repo: acme/gadgets
    dry_run: false
    max_prs_per_poll: 3
    ci: {auto_approve: false}
    exempt_labels: [keep]
    labels:
      - {name: bug, group: type}
      - {name: waiting on author, role: awaiting-author, group: status}
      - {name: needs review, role: awaiting-review, group: status}
      - {name: "spam?", role: possible-spam, group: triage}
      - {name: ci needs review, role: ci-needs-review, group: triage}
      - {name: closed promotional, role: closed-promotional, group: triage}
      - {name: closed no issue, role: closed-no-issue, group: triage}
      - {name: duplicate, role: duplicate, group: status}`

func readShippedConfig(t *testing.T) string {
	t.Helper()

	data, err := os.ReadFile("../../triage.yaml")
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

// loadWith loads the shipped triage.yaml with its repo line replaced.
func loadWith(t *testing.T, repoLines string) (*Settings, error) {
	t.Helper()

	return configWithEnv(t, repoLines, nil)
}

func configWithEnv(t *testing.T, repoLines string, env map[string]string) (*Settings, error) {
	t.Helper()

	data := readShippedConfig(t)
	if !strings.Contains(data, "\nrepo: owner/name\n") {
		t.Fatal("triage.yaml no longer has the placeholder repo line")
	}

	data = strings.Replace(data, "\nrepo: owner/name\n", "\n"+repoLines+"\n", 1)

	return parseSettings("triage.yaml", []byte(data), func(key string) string { return env[key] })
}

func mustLoadWith(t *testing.T, repoLines string) *Settings {
	t.Helper()

	s, err := loadWith(t, repoLines)
	if err != nil {
		t.Fatal(err)
	}

	return s
}

func TestReposLayerOverSharedSettings(t *testing.T) {
	t.Parallel()

	s := mustLoadWith(t, twoRepos)
	if got := s.Names(); !slices.Equal(got, []string{fixtureRepo, "acme/gadgets"}) {
		t.Fatalf("repos %v", got)
	}

	if s.PollCron != "*/10 * * * *" || s.StatePath != ".bonnie/triage.db" {
		t.Fatalf("shared settings: %+v", s)
	}

	w, _ := s.Repo(fixtureRepo)

	g, _ := s.Repo("ACME/Gadgets")
	if g == nil || g.Owner() != "acme" || g.Name() != "gadgets" {
		t.Fatalf("lookup by name: %+v", g)
	}

	checkPlainRepo(t, w)
	checkRepoOverrides(t, g)
	checkRepoInheritance(t, w, g)
}

func checkPlainRepo(t *testing.T, w *Config) {
	t.Helper()
	// The plain entry is the shared settings.
	if !w.DryRun || w.MaxPRsPerPoll != 10 || !w.CI.AutoApprove || len(w.Labels) != 13 ||
		!slices.Equal(w.ExemptLabels, []string{"triage: keep open"}) {
		t.Fatalf("widgets should match the shared settings: dry_run=%v max=%d ci=%+v labels=%d exempt=%v",
			w.DryRun, w.MaxPRsPerPoll, w.CI, len(w.Labels), w.ExemptLabels)
	}
}

func checkRepoOverrides(t *testing.T, g *Config) {
	t.Helper()
	// A scalar the entry sets replaces the shared one.
	if g.DryRun || g.MaxPRsPerPoll != 3 {
		t.Fatalf("gadgets scalars: dry_run=%v max=%d", g.DryRun, g.MaxPRsPerPoll)
	}
	// A nested mapping changes only the keys it names.
	if g.CI.AutoApprove || g.CI.MaxRisk != 0.10 || !slices.Equal(g.CI.NeverApprovePaths, []string{".github/**"}) {
		t.Fatalf("gadgets ci: %+v", g.CI)
	}
	// A list replaces the shared list.
	if !slices.Equal(g.ExemptLabels, []string{"keep"}) || len(g.Labels) != 8 ||
		g.RoleLabel(RoleAwaitingReview) != "needs review" || g.RoleLabel(RoleReadyForReview) != "" {
		t.Fatalf("gadgets lists: exempt=%v labels=%d", g.ExemptLabels, len(g.Labels))
	}
}

func checkRepoInheritance(t *testing.T, w, g *Config) {
	t.Helper()
	// What it leaves out is inherited.
	if g.Promotional.CloseThreshold != 0.90 || g.Promotional.Comment != w.Promotional.Comment ||
		!g.LinkedIssue.Enabled || g.AwaitingAuthor.NudgeAfterDays != 7 {
		t.Fatalf("gadgets did not inherit: %+v %+v %+v", g.Promotional, g.LinkedIssue, g.AwaitingAuthor)
	}

	if w.RoleLabel(RoleAwaitingReview) != "status: need maintainer response" {
		t.Fatal("one repository's labels leaked into another's")
	}
}

func TestReposValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, lines, want string }{
		{"both", "repo: acme/widgets\nrepos: [acme/gadgets]", "repo or repos, not both"},
		{"twice", "repos: [acme/widgets, Acme/Widgets]", "listed twice"},
		{"bad name", "repos: [acme/widgets, gadgets]", `got "gadgets"`},
		{"no name", "repos:\n  - dry_run: false", `got ""`},
		{"shared key", "repos:\n  - repo: acme/widgets\n    poll_cron: \"* * * * *\"", "repos[0]: poll_cron is shared"},
		{"not an entry", "repos: [[acme/widgets]]", "repos[0] must be"},
		// An entry's settings are validated like the shared ones, and the
		// error says whose they are.
		{"entry settings",
			"repos:\n  - acme/widgets\n  - repo: acme/gadgets\n    labels: [{name: bug, group: type}]",
			"acme/gadgets: no label has role"},
	} {
		_, err := loadWith(t, tc.lines)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want error containing %q, got %v", tc.name, tc.want, err)
		}
	}
}

func TestSingleRepo(t *testing.T) {
	t.Parallel()
	// One repo in the file, still the common case.
	s := mustLoadWith(t, "repo: acme/widgets")
	if !slices.Equal(s.Names(), []string{fixtureRepo}) {
		t.Fatalf("single repo: %v", s.Names())
	}
}

func TestEnvironmentPicksRepos(t *testing.T) {
	t.Parallel()
	// GITHUB_REPO picks what to watch; a picked repository with an entry
	// keeps its settings, any other gets the shared ones.
	s, err := configWithEnv(t, twoRepos, map[string]string{
		"GITHUB_REPO": "acme/gadgets, acme/other", "TRIAGE_DRY_RUN": "true", "TRIAGE_DB": "/tmp/x.db",
	})
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(s.Names(), []string{"acme/gadgets", "acme/other"}) || s.StatePath != "/tmp/x.db" {
		t.Fatalf("env overrides: %v %s", s.Names(), s.StatePath)
	}

	g, _ := s.Repo("acme/gadgets")

	o, _ := s.Repo("acme/other")
	if g.MaxPRsPerPoll != 3 || len(g.Labels) != 8 || o.MaxPRsPerPoll != 10 || len(o.Labels) != 13 {
		t.Fatalf("picked repos have the wrong settings: gadgets max=%d labels=%d, other max=%d labels=%d",
			g.MaxPRsPerPoll, len(g.Labels), o.MaxPRsPerPoll, len(o.Labels))
	}
	// TRIAGE_DRY_RUN wins over every entry.
	if !g.DryRun || !o.DryRun {
		t.Fatal("TRIAGE_DRY_RUN did not reach every repository")
	}
}

// fakeGitHub serves one open, clean PR #1 in every repository in repos and
// 404s for any other. It records the writes it receives.
type fakeGitHub struct {
	*httptest.Server

	mu     sync.Mutex
	writes []string
}

func newFakeGitHub(t *testing.T, repos ...string) *fakeGitHub {
	t.Helper()

	f := new(fakeGitHub)
	f.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		if r.URL.Path == "/user" {
			send(map[string]any{"login": "triage-bot"})

			return
		}

		if r.URL.Path == "/graphql" {
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{
				"closingIssuesReferences":{"nodes":[{"number":3,"repository":{"nameWithOwner":"acme/x"}}]},
				"reviewThreads":{"nodes":[]},"commits":{"nodes":[]}}}}}`))

			return
		}

		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/repos/"), "/", 3)
		if len(parts) < 3 || !slices.Contains(repos, parts[0]+"/"+parts[1]) {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)

			return
		}

		repo, rest := parts[0]+"/"+parts[1], parts[2]

		if r.Method != http.MethodGet {
			var body struct {
				Labels []string `json:"labels"`
				Name   string   `json:"name"`
			}

			_ = json.NewDecoder(r.Body).Decode(&body)

			f.mu.Lock()
			f.writes = append(f.writes, strings.TrimSpace(
				r.Method+" "+repo+" "+rest+" "+strings.Join(body.Labels, ",")+body.Name))
			f.mu.Unlock()
			send(map[string]any{})

			return
		}

		send(fakeRepoResponse(repo, rest, r))
	}))
	t.Cleanup(f.Close)

	return f
}

func fakeRepoResponse(repo, rest string, r *http.Request) any {
	pr := func(repo string) map[string]any {
		return map[string]any{
			"number": 1, "title": "Fix crash in " + repo, "body": "Fixes the crash.", "state": "open",
			"user": map[string]any{"login": "alice", "type": "User"}, "author_association": "CONTRIBUTOR",
			"created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-02T00:00:00Z",
			"head": map[string]any{"sha": "abc123"}, "base": map[string]any{"ref": "main"},
			"mergeable": true, "mergeable_state": "clean", "changed_files": 1,
		}
	}

	switch {
	case rest == "pulls" && r.URL.Query().Get("state") == "open":
		return []any{pr(repo)}
	case rest == "pulls/1":
		return pr(repo)
	case rest == "pulls/1/files":
		return []any{map[string]any{"filename": "list.go", "status": "modified", "additions": 1, "patch": "+x"}}
	case strings.HasSuffix(rest, "/check-runs"):
		return map[string]any{"check_runs": []any{}}
	case strings.HasSuffix(rest, "/status"):
		return map[string]any{"statuses": []any{}}
	case rest == "actions/runs":
		return map[string]any{"workflow_runs": []any{}}
	default: // comments, reviews, closed PRs, labels
		return []any{}
	}
}

// install gives this test its own state and GitHub clients.
func install(t *testing.T, s *Settings, f *fakeGitHub) {
	t.Helper()
	s.StatePath = filepath.Join(t.TempDir(), "triage.db")
	t.Cleanup(func() {
		if s.store != nil {
			err := s.store.db.Close()
			if err != nil {
				t.Errorf("close test database: %v", err)
			}
		}
	})

	for _, c := range s.Repos {
		g := newClient(c, "t", f.URL, f.Client())
		c.client = func() (*GitHub, error) { return g, nil }
	}
}

func keys(ds []schedule.Dispatch) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = d.Key
	}

	return out
}

func TestPollAndTriageAcrossRepos(t *testing.T) {
	t.Parallel()
	s := mustLoadWith(t, twoRepos)
	gh := newFakeGitHub(t, fixtureRepo, "acme/gadgets")
	install(t, s, gh)

	ctx := context.Background()

	// Both repositories have a PR #1; each gets its own run.
	ds, err := s.Prepare(ctx, zeroFire())
	if err != nil {
		t.Fatal(err)
	}

	if got := keys(ds); !slices.Equal(got, []string{fixtureKey, "acme/gadgets#1"}) {
		t.Fatalf("dispatch keys %v", got)
	}

	if want := "acme/gadgets#1"; ds[1].Input.Text != want {
		t.Fatalf("dispatch text %q, want %q", ds[1].Input.Text, want)
	}

	checkInvalidRuns(ctx, t, s)
	runRepoDispatches(ctx, t, s, ds)
	checkGadgetWrites(t, gh)

	// Both are triaged now, each under its own repository's row.
	ds, err = s.Prepare(ctx, zeroFire())
	if err != nil || len(ds) != 0 {
		t.Fatalf("second poll: %v %v", keys(ds), err)
	}
	// widgets was a dry run; turning that off makes only widgets due again.
	w, _ := s.Repo(fixtureRepo)
	w.DryRun = false

	ds, err = s.Prepare(ctx, zeroFire())
	if err != nil || !slices.Equal(keys(ds), []string{fixtureKey}) {
		t.Fatalf("third poll: %v %v", keys(ds), err)
	}
}

func checkInvalidRuns(ctx context.Context, t *testing.T, s *Settings) {
	t.Helper()

	_, err := inspect(ctx, s, "run-x", "", 1, nil)
	if err == nil || !strings.Contains(err.Error(), "repo is required") {
		t.Fatalf("missing repo: %v", err)
	}

	_, err = inspect(ctx, s, "run-x", "acme/other", 1, nil)
	if err == nil || !strings.Contains(err.Error(), "not a watched repository") {
		t.Fatalf("unknown repo: %v", err)
	}

	_, err = s.open(ctx, "run-x", 1)
	if err == nil {
		t.Fatal("allowed run without plan")
	}
}

func newRepoRunner(t *testing.T, s *Settings, calls *int) *runtime.Runner {
	t.Helper()

	factory := func(_ context.Context, session *runtime.Session) (runtime.Agent, error) {
		w := s.NewWorker(session)
		w.decide = func(_ context.Context, req kit.DecisionRequest) (*kit.DecisionResult, error) {
			(*calls)++

			if req.Model != s.DecisionModel {
				t.Errorf("model %q", req.Model)
			}

			result := new(kit.DecisionResult)

			for _, q := range req.Questions {
				var ans kit.DecisionAnswer

				ans.ID, ans.Type, ans.Probability = q.ID, q.Type, 0.01
				if q.Type == kit.DecisionChoice {
					ans.Choice = q.Options[0].Name
				}

				result.Answers = append(result.Answers, ans)
			}

			return result, nil
		}

		return w, nil
	}

	return runtime.NewRunner(runtime.NewMemoryJournal(), factory)
}

func runRepoDispatches(ctx context.Context, t *testing.T, s *Settings, ds []schedule.Dispatch) {
	t.Helper()

	st, err := OpenStore(ctx, s)
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	runner := newRepoRunner(t, s, &calls)

	_, err = runner.Start(ctx, "unscheduled", ds[0].Input)
	if err == nil {
		t.Fatal("unscheduled input accepted")
	}

	for i, d := range ds {
		runID := []string{"run-w", "run-g"}[i]
		d.Input.Trigger = new(runtime.Trigger)
		d.Input.Trigger.ScheduleName = ScheduleName

		run, err := runner.Start(ctx, runID, d.Input)
		if err != nil {
			t.Fatal(err)
		}

		plan := checkRepoPlan(ctx, t, st, runID, s.Repos[i], i == 0)

		if !strings.Contains(run.Response, d.Key) {
			t.Fatalf("missing summary %q", run.Response)
		}

		_, err = s.Execute(ctx, runID, plan)
		if err != nil {
			t.Fatal(err)
		}

		if i == 0 {
			_, err = runner.Start(ctx, "another-dry-run", d.Input)
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	if calls != 2 {
		t.Fatalf("expected one decision per repo across fresh runs; got %d", calls)
	}
}

func checkRepoPlan(ctx context.Context, t *testing.T, st *Store, runID string, c *Config, dryRun bool) *Plan {
	t.Helper()

	plan, err := st.Plan(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}

	if plan == nil || plan.Repo != c.Repo || plan.DryRun != dryRun ||
		!slices.Equal(plan.HostLabels, []string{c.RoleLabel(RoleAwaitingReview)}) {
		t.Fatalf("unexpected plan: %+v", plan)
	}

	return plan
}

func checkGadgetWrites(t *testing.T, gh *fakeGitHub) {
	t.Helper()
	// Every write went to gadgets: its eight labels created, then two set.
	// widgets is a dry run and got none.
	gh.mu.Lock()
	writes := slices.Clone(gh.writes)
	gh.mu.Unlock()

	if len(writes) != 9 || writes[8] != "POST acme/gadgets issues/1/labels needs review,bug" {
		t.Fatalf("writes: %q", writes)
	}

	for _, w := range writes {
		if !strings.HasPrefix(w, "POST acme/gadgets ") {
			t.Fatalf("write outside gadgets: %q", w)
		}
	}
}

func TestPollSurvivesOneBadRepo(t *testing.T) {
	t.Parallel()

	s, err := loadWith(t, "repos: [acme/missing, acme/widgets]")
	if err != nil {
		t.Fatal(err)
	}

	install(t, s, newFakeGitHub(t, fixtureRepo))

	// The repository that cannot be read does not stop the other.
	ds, err := s.Prepare(context.Background(), zeroFire())
	if err != nil || !slices.Equal(keys(ds), []string{fixtureKey}) {
		t.Fatalf("poll with one bad repo: %v %v", keys(ds), err)
	}

	// With nothing to dispatch, the poll fails and names the repository.
	s.Repos = s.Repos[:1]

	ds, err = s.Prepare(context.Background(), zeroFire())
	if len(ds) != 0 || err == nil || !strings.Contains(err.Error(), "acme/missing: ") ||
		!strings.Contains(err.Error(), "404") {
		t.Fatalf("poll of only a bad repo: %v %v", keys(ds), err)
	}
}

func TestOneRepoNeedsNoRepoArgument(t *testing.T) {
	t.Parallel()

	s, err := loadWith(t, "repo: acme/widgets")
	if err != nil {
		t.Fatal(err)
	}

	install(t, s, newFakeGitHub(t, fixtureRepo))

	f := newFakeDecide(fixtureBug, nil)

	p, err := inspect(context.Background(), s, "run-1", "", 1, f.decide)
	if err != nil || p.Repo != fixtureRepo {
		t.Fatalf("inspect without repo: %v %+v", err, p)
	}
}

// The commented example in triage.yaml has to load once it is uncommented.
func TestDocumentedReposExampleLoads(t *testing.T) {
	t.Parallel()

	_, rest, ok := strings.Cut(readShippedConfig(t), "\n# repos:\n")
	if !ok {
		t.Fatal("triage.yaml no longer has the commented repos example")
	}

	var builder strings.Builder

	builder.WriteString("repos:\n")

	for line := range strings.SplitSeq(rest, "\n") {
		if !strings.HasPrefix(line, "#   ") {
			break
		}

		builder.WriteString(strings.TrimPrefix(line, "# ") + "\n")
	}

	example := builder.String()

	s, err := loadWith(t, strings.TrimSuffix(example, "\n"))
	if err != nil {
		t.Fatalf("%v\n%s", err, example)
	}

	if got := s.Names(); !slices.Equal(got, []string{"your-org/first", "your-org/second"}) {
		t.Fatalf("repos %v from\n%s", got, example)
	}

	second := s.Repos[1]
	if second.DryRun || second.LinkedIssue.Enabled || !second.LinkedIssue.AcceptMentions ||
		!slices.Equal(second.Maintainers, []string{"alice"}) {
		t.Fatalf("example overrides not applied: dry_run=%v linked_issue=%+v maintainers=%v",
			second.DryRun, second.LinkedIssue, second.Maintainers)
	}
}

// The decision model belongs to the whole agent: read from the top level, defaulted
// when absent, and refused inside a repos entry.
func TestLoadDecisionModel(t *testing.T) {
	t.Parallel()

	s, err := loadWith(t, "repos: [acme/widgets, acme/gadgets]")
	if err != nil {
		t.Fatal(err)
	}

	if s.DecisionModel != DefaultDecisionModel {
		t.Fatalf("shipped decision model: %q", s.DecisionModel)
	}

	_, err = loadWith(t, "repos:\n  - repo: acme/widgets\n    decision_model: p/decide")
	if err == nil || !strings.Contains(err.Error(), "decision_model is shared") {
		t.Fatalf("decision_model in an entry: %v", err)
	}

	// Legacy model keys are ignored and decision_model still defaults.
	var kept []string

	for line := range strings.SplitSeq(readShippedConfig(t), "\n") {
		if !strings.HasPrefix(line, "decision_model:") {
			kept = append(kept, line)
		}
	}

	f := filepath.Join(t.TempDir(), "triage.yaml")
	body := strings.Replace(strings.Join(kept, "\n"), "\nrepo: owner/name\n", "\nrepo: acme/widgets\nmodel: p/chat\n", 1)

	err = os.WriteFile(f, []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	s, err = Load(f)
	if err != nil {
		t.Fatal(err)
	}

	if s.DecisionModel != DefaultDecisionModel {
		t.Fatalf("default decision model: %q", s.DecisionModel)
	}
}

func zeroFire() schedule.Fire {
	var fire schedule.Fire

	return fire
}
