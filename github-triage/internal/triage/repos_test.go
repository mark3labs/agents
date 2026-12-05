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

	"github.com/mark3labs/bonnie"
	"github.com/mark3labs/bonnie/schedule"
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

// loadWith loads the shipped triage.yaml with its repo line replaced.
func loadWith(t *testing.T, repoLines string) (*Settings, error) {
	t.Helper()
	data, err := os.ReadFile("../../triage.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "\nrepo: owner/name\n") {
		t.Fatal("triage.yaml no longer has the placeholder repo line")
	}
	f := filepath.Join(t.TempDir(), "triage.yaml")
	data = []byte(strings.Replace(string(data), "\nrepo: owner/name\n", "\n"+repoLines+"\n", 1))
	if err := os.WriteFile(f, data, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"GITHUB_REPO", "TRIAGE_DRY_RUN", "TRIAGE_DB"} {
		if _, set := os.LookupEnv(k); !set {
			t.Setenv(k, "")
		}
	}
	return Load(f)
}

func TestReposLayerOverSharedSettings(t *testing.T) {
	s, err := loadWith(t, twoRepos)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Names(); !slices.Equal(got, []string{"acme/widgets", "acme/gadgets"}) {
		t.Fatalf("repos %v", got)
	}
	if s.PollCron != "*/10 * * * *" || s.StatePath != ".bonnie/triage.db" {
		t.Fatalf("shared settings: %+v", s)
	}
	w, _ := s.Repo("acme/widgets")
	g, _ := s.Repo("ACME/Gadgets")
	if g == nil || g.Owner() != "acme" || g.Name() != "gadgets" {
		t.Fatalf("lookup by name: %+v", g)
	}

	// The plain entry is the shared settings.
	if !w.DryRun || w.MaxPRsPerPoll != 10 || !w.CI.AutoApprove || len(w.Labels) != 13 ||
		!slices.Equal(w.ExemptLabels, []string{"triage: keep open"}) {
		t.Fatalf("widgets should match the shared settings: dry_run=%v max=%d ci=%+v labels=%d exempt=%v",
			w.DryRun, w.MaxPRsPerPoll, w.CI, len(w.Labels), w.ExemptLabels)
	}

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
	for _, tc := range []struct{ name, lines, want string }{
		{"both", "repo: acme/widgets\nrepos: [acme/gadgets]", "repo or repos, not both"},
		{"twice", "repos: [acme/widgets, Acme/Widgets]", "listed twice"},
		{"bad name", "repos: [acme/widgets, gadgets]", `got "gadgets"`},
		{"no name", "repos:\n  - dry_run: false", `got ""`},
		{"shared key", "repos:\n  - repo: acme/widgets\n    poll_cron: \"* * * * *\"", "repos[0]: poll_cron is shared"},
		{"not an entry", "repos: [[acme/widgets]]", "repos[0] must be"},
		// An entry's settings are validated like the shared ones, and the
		// error says whose they are.
		{"entry settings", "repos:\n  - acme/widgets\n  - repo: acme/gadgets\n    labels: [{name: bug, group: type}]", "acme/gadgets: no label has role"},
	} {
		if _, err := loadWith(t, tc.lines); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want error containing %q, got %v", tc.name, tc.want, err)
		}
	}
}

func TestEnvironmentPicksRepos(t *testing.T) {
	// One repo in the file, still the common case.
	s, err := loadWith(t, "repo: acme/widgets")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Names(), []string{"acme/widgets"}) {
		t.Fatalf("single repo: %v", s.Names())
	}

	// GITHUB_REPO picks what to watch; a picked repository with an entry
	// keeps its settings, any other gets the shared ones.
	t.Setenv("GITHUB_REPO", "acme/gadgets, acme/other")
	t.Setenv("TRIAGE_DRY_RUN", "true")
	t.Setenv("TRIAGE_DB", "/tmp/x.db")
	s, err = loadWith(t, twoRepos)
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
	f := &fakeGitHub{}
	pr := func(repo string) map[string]any {
		return map[string]any{
			"number": 1, "title": "Fix crash in " + repo, "body": "Fixes the crash.", "state": "open",
			"user": map[string]any{"login": "alice", "type": "User"}, "author_association": "CONTRIBUTOR",
			"created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-02T00:00:00Z",
			"head": map[string]any{"sha": "abc123"}, "base": map[string]any{"ref": "main"},
			"mergeable": true, "mergeable_state": "clean", "changed_files": 1,
		}
	}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		if r.URL.Path == "/user" {
			send(map[string]any{"login": "triage-bot"})
			return
		}
		if r.URL.Path == "/graphql" {
			w.Write([]byte(`{"data":{"repository":{"pullRequest":{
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
			f.writes = append(f.writes, strings.TrimSpace(r.Method+" "+repo+" "+rest+" "+strings.Join(body.Labels, ",")+body.Name))
			f.mu.Unlock()
			send(map[string]any{})
			return
		}
		switch {
		case rest == "pulls" && r.URL.Query().Get("state") == "open":
			send([]any{pr(repo)})
		case rest == "pulls/1":
			send(pr(repo))
		case rest == "pulls/1/files":
			send([]any{map[string]any{"filename": "list.go", "status": "modified", "additions": 1, "patch": "+x"}})
		case strings.HasSuffix(rest, "/check-runs"):
			send(map[string]any{"check_runs": []any{}})
		case strings.HasSuffix(rest, "/status"):
			send(map[string]any{"statuses": []any{}})
		case rest == "actions/runs":
			send(map[string]any{"workflow_runs": []any{}})
		default: // comments, reviews, closed PRs, labels
			send([]any{})
		}
	}))
	t.Cleanup(f.Close)
	return f
}

// install makes s the process's settings, with an empty store and clients
// that talk to f.
func install(t *testing.T, s *Settings, f *fakeGitHub) {
	t.Helper()
	reset := func() {
		if storeInst != nil {
			storeInst.db.Close()
		}
		storeInst, loaded, loadErr = nil, nil, nil
		loadOnce = sync.Once{}
		ghClients = map[string]*GitHub{}
	}
	reset()
	t.Cleanup(reset)
	s.StatePath = filepath.Join(t.TempDir(), "triage.db")
	loadOnce.Do(func() { loaded = s })
	for _, c := range s.Repos {
		ghClients[strings.ToLower(c.Repo)] = &GitHub{owner: c.Owner(), name: c.Name(), token: "t", base: f.URL, http: f.Client()}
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
	s, err := loadWith(t, twoRepos)
	if err != nil {
		t.Fatal(err)
	}
	gh := newFakeGitHub(t, "acme/widgets", "acme/gadgets")
	install(t, s, gh)
	ctx := context.Background()

	// Both repositories have a PR #1; each gets its own run.
	ds, err := Prepare(ctx, schedule.Fire{})
	if err != nil {
		t.Fatal(err)
	}
	if got := keys(ds); !slices.Equal(got, []string{"acme/widgets#1", "acme/gadgets#1"}) {
		t.Fatalf("dispatch keys %v", got)
	}
	if want := "Triage pull request #1 in acme/gadgets."; ds[1].Input.Text != want {
		t.Fatalf("dispatch text %q, want %q", ds[1].Input.Text, want)
	}

	scope := func(run string, typ string) bonnie.ToolScope {
		f := &fakeDecide{typ: typ, p: map[string]float64{"promotional": 0.01}}
		return bonnie.ToolScope{RunScope: bonnie.RunScope{RunID: run, Decide: f.decide}}
	}

	// With two repositories, inspect_pr has to be told which.
	if _, err := Inspect(ctx, scope("run-x", "bug"), "", 1); err == nil || !strings.Contains(err.Error(), "repo is required") {
		t.Fatalf("missing repo: %v", err)
	}
	if _, err := Inspect(ctx, scope("run-x", "bug"), "acme/other", 1); err == nil || !strings.Contains(err.Error(), "not a watched repository") {
		t.Fatalf("unknown repo: %v", err)
	}
	if _, err := SetLabels(ctx, "run-x", 1, "", nil); err == nil || !strings.Contains(err.Error(), "inspect_pr first") {
		t.Fatalf("a run with no plan set labels: %v", err)
	}

	// gadgets writes for real, under its own labels. The tools after
	// inspect_pr take no repo: the run's plan carries it.
	out, err := Inspect(ctx, scope("run-g", "bug"), "acme/gadgets", 1)
	if err != nil {
		t.Fatal(err)
	}
	var plan Plan
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Repo != "acme/gadgets" || plan.DryRun || !slices.Equal(plan.HostLabels, []string{"needs review"}) {
		t.Fatalf("gadgets plan: %+v", plan)
	}
	// widgets is inspected in between, in another run, to show the runs do
	// not share a repository.
	out, err = Inspect(ctx, scope("run-w", "type: bug"), "acme/widgets", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Repo != "acme/widgets" || !plan.DryRun || !slices.Equal(plan.HostLabels, []string{"status: need maintainer response"}) {
		t.Fatalf("widgets plan: %+v", plan)
	}
	for _, run := range []string{"run-g", "run-w"} {
		if _, err := SetLabels(ctx, run, 1, "", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := Finish(ctx, run, 1, "done"); err != nil {
			t.Fatal(err)
		}
	}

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

	// Both are triaged now, each under its own repository's row.
	if ds, err = Prepare(ctx, schedule.Fire{}); err != nil || len(ds) != 0 {
		t.Fatalf("second poll: %v %v", keys(ds), err)
	}
	// widgets was a dry run; turning that off makes only widgets due again.
	w, _ := s.Repo("acme/widgets")
	w.DryRun = false
	if ds, err = Prepare(ctx, schedule.Fire{}); err != nil || !slices.Equal(keys(ds), []string{"acme/widgets#1"}) {
		t.Fatalf("third poll: %v %v", keys(ds), err)
	}
}

func TestPollSurvivesOneBadRepo(t *testing.T) {
	s, err := loadWith(t, "repos: [acme/missing, acme/widgets]")
	if err != nil {
		t.Fatal(err)
	}
	install(t, s, newFakeGitHub(t, "acme/widgets"))

	// The repository that cannot be read does not stop the other.
	ds, err := Prepare(context.Background(), schedule.Fire{})
	if err != nil || !slices.Equal(keys(ds), []string{"acme/widgets#1"}) {
		t.Fatalf("poll with one bad repo: %v %v", keys(ds), err)
	}

	// With nothing to dispatch, the poll fails and names the repository.
	s.Repos = s.Repos[:1]
	ds, err = Prepare(context.Background(), schedule.Fire{})
	if len(ds) != 0 || err == nil || !strings.Contains(err.Error(), "acme/missing: ") || !strings.Contains(err.Error(), "404") {
		t.Fatalf("poll of only a bad repo: %v %v", keys(ds), err)
	}
}

func TestOneRepoNeedsNoRepoArgument(t *testing.T) {
	s, err := loadWith(t, "repo: acme/widgets")
	if err != nil {
		t.Fatal(err)
	}
	install(t, s, newFakeGitHub(t, "acme/widgets"))
	f := &fakeDecide{typ: "type: bug"}
	out, err := Inspect(context.Background(), bonnie.ToolScope{RunScope: bonnie.RunScope{RunID: "run-1", Decide: f.decide}}, "", 1)
	if err != nil || !strings.Contains(out, `"repo": "acme/widgets"`) {
		t.Fatalf("inspect without repo: %v\n%s", err, out)
	}
}

// The commented example in triage.yaml has to load once it is uncommented.
func TestDocumentedReposExampleLoads(t *testing.T) {
	data, err := os.ReadFile("../../triage.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(data), "\n# repos:\n")
	if !ok {
		t.Fatal("triage.yaml no longer has the commented repos example")
	}
	example := "repos:\n"
	for _, line := range strings.Split(rest, "\n") {
		if !strings.HasPrefix(line, "#   ") {
			break
		}
		example += strings.TrimPrefix(line, "# ") + "\n"
	}
	s, err := loadWith(t, strings.TrimSuffix(example, "\n"))
	if err != nil {
		t.Fatalf("%v\n%s", err, example)
	}
	if got := s.Names(); !slices.Equal(got, []string{"your-org/first", "your-org/second"}) {
		t.Fatalf("repos %v from\n%s", got, example)
	}
	second := s.Repos[1]
	if second.DryRun || second.LinkedIssue.Enabled || !second.LinkedIssue.AcceptMentions || !slices.Equal(second.Maintainers, []string{"alice"}) {
		t.Fatalf("example overrides not applied: dry_run=%v linked_issue=%+v maintainers=%v", second.DryRun, second.LinkedIssue, second.Maintainers)
	}
}

// The models belong to the whole agent: read from the top level, defaulted
// when absent, and refused inside a repos entry.
func TestLoadModels(t *testing.T) {
	s, err := loadWith(t, "repos: [acme/widgets, acme/gadgets]")
	if err != nil {
		t.Fatal(err)
	}
	if s.Model != DefaultModel || s.DecisionModel != DefaultDecisionModel {
		t.Fatalf("shipped models: %q %q", s.Model, s.DecisionModel)
	}
	if _, err := loadWith(t, "repos:\n  - repo: acme/widgets\n    decision_model: p/decide"); err == nil || !strings.Contains(err.Error(), "decision_model is shared") {
		t.Fatalf("decision_model in an entry: %v", err)
	}

	// A file that names no models gets the defaults.
	data, err := os.ReadFile("../../triage.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "model:") && !strings.HasPrefix(line, "decision_model:") {
			kept = append(kept, line)
		}
	}
	f := filepath.Join(t.TempDir(), "triage.yaml")
	body := strings.Replace(strings.Join(kept, "\n"), "\nrepo: owner/name\n", "\nrepo: acme/widgets\nmodel: p/chat\n", 1)
	if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err = Load(f)
	if err != nil {
		t.Fatal(err)
	}
	if s.Model != "p/chat" || s.DecisionModel != DefaultDecisionModel {
		t.Fatalf("configured and defaulted models: %q %q", s.Model, s.DecisionModel)
	}
}
