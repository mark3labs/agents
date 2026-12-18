package triage

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/bonnie"
	kit "github.com/mark3labs/kit/pkg/kit"
)

const (
	fixtureChore       = "type: chore"
	fixtureEnhancement = "type: enhancement"
	fixtureReviewBot   = "coderabbitai[bot]"
	fixtureMaint       = "maint"
	questionAuthor     = "awaiting_author"
	questionHarmful    = "ci_harmful"
	questionObfuscated = "ci_obfuscated"
	questionDuplicate  = "dup_3"
	fixtureListPath    = "store/list.go"
)

func testConfig(t *testing.T) *Config {
	t.Helper()

	st, err := loadWith(t, "repo: acme/widgets")
	if err != nil {
		t.Fatal(err)
	}

	return st.Repos[0]
}

// fakeDecide answers by question ID and records the questions it saw.
type fakeDecide struct {
	p     map[string]float64
	typ   string
	seen  []string
	calls int
	state string
}

func newFakeDecide(typ string, probabilities map[string]float64) *fakeDecide {
	return &fakeDecide{typ: typ, p: probabilities, seen: nil, calls: 0, state: ""}
}

func (f *fakeDecide) decide(_ context.Context, req bonnie.DecisionRequest) (*kit.DecisionResult, error) {
	f.calls++
	f.state = req.State.Text
	res := new(kit.DecisionResult)

	res.Answers = make([]kit.DecisionAnswer, 0, len(req.Questions))

	for _, q := range req.Questions {
		f.seen = append(f.seen, q.ID)

		var a kit.DecisionAnswer

		a.ID, a.Type, a.Probability = q.ID, q.Type, f.p[q.ID]
		if q.Type == kit.DecisionChoice {
			a.Choice = f.typ
		}

		res.Answers = append(res.Answers, a)
	}

	return res, nil
}

func snapshot(mut func(s *Snapshot)) *Snapshot {
	created := time.Now().Add(-30 * 24 * time.Hour)
	pr := new(PR)
	pr.Number, pr.State = 7, prOpen
	pr.Title, pr.Body = "Fix crash on empty list", "Fixes the crash."
	pr.User = User{Login: fixtureAlice, Type: "User"}
	pr.AuthorAssociation = "CONTRIBUTOR"
	pr.CreatedAt, pr.Head.SHA = created, fixtureHead
	file := File{
		Filename: fixtureListPath, PreviousFilename: "", Status: "modified",
		Additions: 20, Deletions: 5, Patch: "@@ -1 +1 @@\n-a\n+b",
	}
	pr.Additions, pr.Deletions, pr.ChangedFiles = file.Additions, file.Deletions, 1

	var issue LinkedIssue

	issue.Number, issue.Repository.NameWithOwner = 3, fixtureRepo
	s := new(Snapshot)
	s.Self, s.PR, s.Files = fixtureBot, pr, []File{file}

	s.Graph = &PRGraph{LastCommitAt: created, ClosingIssues: []LinkedIssue{issue}, Threads: nil}
	if mut != nil {
		mut(s)
	}

	return s
}

func TestCleanPRGetsLabelsOnly(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	f := newFakeDecide(fixtureBug, map[string]float64{ClosePromotional: 0.02})

	p, err := Analyze(context.Background(), c, snapshot(nil), f.decide, "k")
	if err != nil {
		t.Fatal(err)
	}

	if p.Close != "" || p.Nudge || len(p.ApproveRuns) > 0 {
		t.Fatalf("unexpected actions: %+v", p)
	}

	if want := []string{"status: need maintainer response"}; !slices.Equal(p.HostLabels, want) {
		t.Fatalf("host labels %v, want %v", p.HostLabels, want)
	}

	if p.ProposedType != fixtureBug {
		t.Fatalf("type %q", p.ProposedType)
	}
}

func TestPromotionalThresholds(t *testing.T) {
	t.Parallel()
	c := testConfig(t)

	for _, tc := range []struct {
		p         float64
		close     string
		spamLabel bool
	}{{0.95, ClosePromotional, false}, {0.7, "", true}, {0.3, "", false}} {
		f := newFakeDecide("type: documentation", map[string]float64{ClosePromotional: tc.p})

		p, err := Analyze(context.Background(), c, snapshot(nil), f.decide, "k")
		if err != nil {
			t.Fatal(err)
		}

		if p.Close != tc.close || slices.Contains(p.HostLabels, "triage: possible spam") != tc.spamLabel {
			t.Errorf("p=%.2f: close=%q labels=%v", tc.p, p.Close, p.HostLabels)
		}

		if tc.close != "" &&
			(!strings.Contains(p.CloseComment, MarkerClosePromotional) ||
				slices.Contains(p.HostLabels, "status: need maintainer response")) {
			t.Errorf("close plan wrong: %+v", p)
		}
	}
}

func TestNoLinkedIssueCloses(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	c.LinkedIssue.AcceptMentions = false
	f := newFakeDecide(fixtureEnhancement, nil)

	p, err := Analyze(context.Background(), c, snapshot(func(s *Snapshot) { s.Graph.ClosingIssues = nil }), f.decide, "k")
	if err != nil {
		t.Fatal(err)
	}

	if p.Close != CloseNoLinkedIssue || !slices.Contains(p.HostLabels, "triage: closed no issue") {
		t.Fatalf("want no-issue close, got %+v", p)
	}

	c.LinkedIssue.Enabled = false

	p, _ = Analyze(context.Background(), c, snapshot(func(s *Snapshot) { s.Graph.ClosingIssues = nil }), f.decide, "k")
	if p.Close != "" {
		t.Fatalf("rule disabled but closed: %+v", p)
	}
}

func TestExemptAuthorsSkipCloseRules(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	f := newFakeDecide(fixtureChore, map[string]float64{ClosePromotional: 0.99})

	p, err := Analyze(context.Background(), c, snapshot(func(s *Snapshot) {
		s.PR.User = User{Login: "dependabot[bot]", Type: "Bot"}
		s.Graph.ClosingIssues = nil
	}), f.decide, "k")
	if err != nil {
		t.Fatal(err)
	}

	if p.Close != "" || p.Exempt == "" || slices.Contains(f.seen, ClosePromotional) {
		t.Fatalf("bot PR not exempt: %+v seen=%v", p, f.seen)
	}
}

func planComment(id int64, login, body string, at time.Time) Comment {
	var c Comment

	c.ID, c.User.Login, c.Body, c.CreatedAt = id, login, body, at
	if login == fixtureMaint {
		c.AuthorAssociation = "MEMBER"
	}

	return c
}

func TestAwaitingAuthorAndNudge(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	asked := time.Now().Add(-10 * 24 * time.Hour)
	withQuestion := func(s *Snapshot) {
		s.IssueComments = []Comment{planComment(1, fixtureMaint, "Can you add a test for this?", asked)}
	}
	f := newFakeDecide(fixtureBug, map[string]float64{questionAuthor: 0.9})

	p, err := Analyze(context.Background(), c, snapshot(withQuestion), f.decide, "k")
	if err != nil {
		t.Fatal(err)
	}

	if p.Status != RoleAwaitingAuthor || !p.Nudge {
		t.Fatalf("want awaiting author with nudge, got status=%q nudge=%v", p.Status, p.Nudge)
	}

	// The author answered afterwards: back to the maintainers, no decision needed.
	f = newFakeDecide(fixtureBug, nil)

	p, _ = Analyze(context.Background(), c, snapshot(func(s *Snapshot) {
		withQuestion(s)
		s.IssueComments = append(s.IssueComments, planComment(2, fixtureAlice, "Done", asked.Add(time.Hour)))
	}), f.decide, "k")
	if p.Status != RoleAwaitingReview || slices.Contains(f.seen, questionAuthor) {
		t.Fatalf("want awaiting review, got %q seen=%v", p.Status, f.seen)
	}

	// Already nudged since the question: no second nudge.
	f = newFakeDecide(fixtureBug, map[string]float64{questionAuthor: 0.9})

	p, _ = Analyze(context.Background(), c, snapshot(func(s *Snapshot) {
		withQuestion(s)
		s.IssueComments = append(s.IssueComments, planComment(3, fixtureBot, "ping "+MarkerNudge, asked.Add(48*time.Hour)))
	}), f.decide, "k")
	if p.Nudge || p.LastNudge == "" {
		t.Fatalf("nudged twice: %+v", p)
	}
}

func pendingCI(s *Snapshot) {
	var run WorkflowRun

	run.ID, run.HeadSHA = 99, fixtureHead
	s.PendingRuns = []WorkflowRun{run}
}

func TestCIGate(t *testing.T) {
	t.Parallel()
	c := testConfig(t)

	f := newFakeDecide(fixtureBug, map[string]float64{questionHarmful: 0.01, questionObfuscated: 0.02})

	p, _ := Analyze(context.Background(), c, snapshot(pendingCI), f.decide, "k")
	if !slices.Equal(p.ApproveRuns, []int64{99}) {
		t.Fatalf("safe PR not approved: %+v", p)
	}

	f = newFakeDecide(fixtureBug, map[string]float64{questionHarmful: 0.4})

	p, _ = Analyze(context.Background(), c, snapshot(pendingCI), f.decide, "k")
	if len(p.ApproveRuns) > 0 || !slices.Contains(p.HostLabels, "triage: ci needs review") {
		t.Fatalf("risky PR approved: %+v", p)
	}

	f = newFakeDecide(fixtureChore, nil)

	p, _ = Analyze(context.Background(), c, snapshot(func(s *Snapshot) {
		pendingCI(s)
		s.Files = append(s.Files, File{
			Filename: ".github/workflows/ci.yml", PreviousFilename: "", Status: "",
			Additions: 1, Deletions: 0, Patch: "+x",
		})
		s.PR.ChangedFiles = 2
	}), f.decide, "k")
	if len(p.ApproveRuns) > 0 || slices.Contains(f.seen, questionHarmful) {
		t.Fatalf("workflow change approved or asked: %+v seen=%v", p, f.seen)
	}
}

func TestGlobAndMentions(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		pat, name string
		want      bool
	}{
		{fixtureWorkflowGlob, ".github/workflows/ci.yml", true},
		{fixtureWorkflowGlob, "src/.github", false},
		{"**/Makefile", "Makefile", true},
		{"**/Makefile", "a/b/Makefile", true},
		{"*.sh", "a/x.sh", false},
	} {
		if got := globMatch(tc.pat, tc.name); got != tc.want {
			t.Errorf("globMatch(%q, %q) = %v", tc.pat, tc.name, got)
		}
	}

	body := "Closes #12, see other/repo#4 and https://github.com/x/y/issues/9. Not color: &#39; or a/b#c"
	matches := reHashRef.FindAllStringSubmatch(body, -1)

	got := make([]string, 0, len(matches))
	for _, m := range matches {
		got = append(got, m[1])
	}

	if !slices.Equal(got, []string{"12"}) {
		t.Errorf("hash refs %v", got)
	}

	if m := reRepoRef.FindAllStringSubmatch(body, -1); len(m) != 1 || m[0][1] != "other/repo" {
		t.Errorf("repo refs %v", m)
	}
}

func TestFingerprintIgnoresBotActivity(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	s := snapshot(nil)
	base := s.Fingerprint(c)
	s.IssueComments = []Comment{
		planComment(5, fixtureBot, "closing "+MarkerCloseNoIssue, time.Time{}),
		planComment(6, "codecov[bot]", "", time.Time{}),
	}

	s.PR.Labels = append(s.PR.Labels, struct {
		Name string `json:"name"`
	}{"triage: possible spam"})
	if s.Fingerprint(c) != base {
		t.Fatal("bot comments or managed labels changed the fingerprint")
	}

	s.IssueComments = append(s.IssueComments, planComment(7, fixtureAlice, "", time.Time{}))
	if s.Fingerprint(c) == base {
		t.Fatal("a human comment did not change the fingerprint")
	}
	// The token can belong to a maintainer: their unmarked comments count.
	withHuman := s.Fingerprint(c)

	s.IssueComments = append(s.IssueComments, planComment(8, fixtureBot, "Could you add a test?", time.Time{}))
	if s.Fingerprint(c) == withHuman {
		t.Fatal("the token owner's own comment was ignored")
	}
}

func TestRenamedRoleLabels(t *testing.T) {
	t.Parallel()

	c := testConfig(t)
	for i, l := range c.Labels {
		switch l.Role {
		case RoleAwaitingReview:
			c.Labels[i].Name = fixtureNeedsReview
		case RolePossibleSpam:
			c.Labels[i].Name = "spam?"
		}
	}

	err := c.validate()
	if err != nil {
		t.Fatal(err)
	}

	f := newFakeDecide(fixtureBug, nil)

	p, err := Analyze(context.Background(), c, snapshot(nil), f.decide, "k")
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{fixtureNeedsReview}; !slices.Equal(p.HostLabels, want) {
		t.Fatalf("host labels %v, want %v", p.HostLabels, want)
	}

	if !c.Managed(fixtureNeedsReview) {
		t.Fatal("a role label must be managed whatever its group")
	}
}

func TestRoleValidation(t *testing.T) {
	t.Parallel()

	c := testConfig(t)
	for i, l := range c.Labels {
		if l.Role == RolePossibleSpam {
			c.Labels[i].Role = ""
		}
	}

	err := c.validate()
	if err == nil || !strings.Contains(err.Error(), RolePossibleSpam) {
		t.Fatalf("missing role not reported: %v", err)
	}

	c = testConfig(t)
	c.Labels = append(c.Labels, Label{
		Name: "spam?", Group: GroupTriage, Role: RolePossibleSpam,
		Color: "", Description: "", Paths: nil,
	})

	err = c.validate()
	if err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("duplicate role not reported: %v", err)
	}
}

func ciState(ci string) MergeState {
	return MergeState{CI: ci, Failing: nil, FailedAt: time.Time{}, Conflict: false}
}

func green(s *Snapshot) { s.Merge = ciState(CISuccess) }

func TestStatusFromCIAndConflicts(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	failed := ciState(CIFailure)
	failed.Failing, failed.FailedAt = []string{fixtureLint}, time.Now().Add(-time.Hour)
	conflict := ciState(CISuccess)

	conflict.Conflict = true
	for _, tc := range []struct {
		name   string
		merge  MergeState
		status string
	}{
		{"green", ciState(CISuccess), RoleReadyForReview},
		{"pending", ciState(CIPending), RoleAwaitingReview},
		{"no checks yet", ciState(CINone), RoleAwaitingReview},
		{"failing", failed, RoleAwaitingAuthor},
		{"conflict", conflict, RoleAwaitingAuthor},
	} {
		f := newFakeDecide(fixtureBug, nil)

		p, err := Analyze(context.Background(), c, snapshot(func(s *Snapshot) { s.Merge = tc.merge }), f.decide, "k")
		if err != nil {
			t.Fatal(err)
		}

		if p.Status != tc.status {
			t.Errorf("%s: status %q, want %q (reasons %v)", tc.name, p.Status, tc.status, p.Reasons)
		}

		if slices.Contains(f.seen, questionAuthor) {
			t.Errorf("%s: asked the model with no open messages", tc.name)
		}
	}

	// Without a ready-for-review label, a green PR gets awaiting-review.
	for i, l := range c.Labels {
		if l.Role == RoleReadyForReview {
			c.Labels[i].Role = ""
		}
	}

	err := c.validate()
	if err != nil {
		t.Fatal(err)
	}

	p, _ := Analyze(context.Background(), c, snapshot(green), newFakeDecide(fixtureBug, nil).decide, "k")
	if p.Status != RoleAwaitingReview {
		t.Fatalf("no ready role: status %q", p.Status)
	}
}

func TestAuthorReplyStatus(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	asked := time.Now().Add(-48 * time.Hour)

	replied := func(s *Snapshot) {
		green(s)
		s.IssueComments = []Comment{
			planComment(1, fixtureMaint, "Please add a test.", asked),
			planComment(2, fixtureAlice, "Added in abc123.", asked.Add(time.Hour)),
		}
	}
	for _, tc := range []struct {
		name   string
		p      float64
		mut    func(s *Snapshot)
		status string
		asked  bool
	}{
		{"statement", 0.1, replied, RoleReadyForReview, true},
		{"question", 0.9, replied, RoleAwaitingReview, true},
		// Not green: awaiting-review either way, so the model is not asked.
		{"pending CI", 0.1, func(s *Snapshot) { replied(s); s.Merge = ciState(CIPending) }, RoleAwaitingReview, false},
		// A maintainer spoke last (and is not waiting on the author): the
		// author's older comment is not an open question.
		{"maintainer spoke last", 0.9, func(s *Snapshot) {
			replied(s)
			s.IssueComments = append(s.IssueComments, planComment(3, fixtureMaint, "Thanks!", asked.Add(2*time.Hour)))
		}, RoleReadyForReview, false},
		// A question on a PR no maintainer has commented on yet.
		{"unprompted question", 0.9, func(s *Snapshot) {
			green(s)
			s.IssueComments = []Comment{planComment(1, fixtureAlice, "Should this be behind a flag?", asked)}
		}, RoleAwaitingReview, true},
	} {
		f := newFakeDecide(fixtureBug, map[string]float64{"awaiting_maintainer": tc.p})

		p, err := Analyze(context.Background(), c, snapshot(tc.mut), f.decide, "k")
		if err != nil {
			t.Fatal(err)
		}

		if p.Status != tc.status || slices.Contains(f.seen, "awaiting_maintainer") != tc.asked {
			t.Errorf("%s: status %q, want %q; seen %v (reasons %v)", tc.name, p.Status, tc.status, f.seen, p.Reasons)
		}
	}
}

func thread(t *testing.T, js string) Thread {
	t.Helper()

	var th Thread

	err := json.Unmarshal([]byte(js), &th)
	if err != nil {
		t.Fatal(err)
	}

	return th
}

func TestReviewBotThreads(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	c.ReviewBots = []string{fixtureReviewBot}
	open := `{"isResolved":false,"isOutdated":false,"path":"server/x.go","comments":{"nodes":[
		{"author":{"login":"coderabbitai[bot]"},"body":"Potential nil dereference here.",
		 "createdAt":"2026-10-01T00:00:00Z"}]}}`
	answered := `{"isResolved":false,"isOutdated":false,"path":"server/x.go","comments":{"nodes":[
		{"author":{"login":"coderabbitai[bot]"},"body":"Potential nil dereference here.",
		 "createdAt":"2026-10-01T00:00:00Z"},
		{"author":{"login":"alice"},"body":"Not reachable, see the guard above.","createdAt":"2026-10-02T00:00:00Z"}]}}`

	f := newFakeDecide(fixtureBug, map[string]float64{questionAuthor: 0.85})

	p, _ := Analyze(context.Background(), c, snapshot(func(s *Snapshot) {
		green(s)
		s.Graph.Threads = []Thread{thread(t, open)}
	}), f.decide, "k")
	if p.Status != RoleAwaitingAuthor || !slices.Contains(f.seen, questionAuthor) {
		t.Fatalf("open bot thread: status %q seen %v", p.Status, f.seen)
	}

	f = newFakeDecide(fixtureBug, map[string]float64{questionAuthor: 0.85})

	p, _ = Analyze(context.Background(), c, snapshot(func(s *Snapshot) {
		green(s)
		s.Graph.Threads = []Thread{thread(t, answered)}
	}), f.decide, "k")
	if p.Status != RoleReadyForReview || slices.Contains(f.seen, questionAuthor) {
		t.Fatalf("answered bot thread: status %q seen %v", p.Status, f.seen)
	}

	// A bot that is not in review_bots is ignored.
	c.ReviewBots = nil
	f = newFakeDecide(fixtureBug, map[string]float64{questionAuthor: 0.85})

	p, _ = Analyze(context.Background(), c, snapshot(func(s *Snapshot) {
		green(s)
		s.Graph.Threads = []Thread{thread(t, open)}
	}), f.decide, "k")
	if p.Status != RoleReadyForReview {
		t.Fatalf("unlisted bot counted: status %q", p.Status)
	}
}

func crashCandidate(number int, created time.Time) Candidate {
	return Candidate{
		Number: number, Title: "fix(store): crash on empty list", Files: []string{fixtureListPath},
		CreatedAt: created, Body: "", Merged: false, Author: ""}
}

func TestDuplicates(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	now := time.Now()
	others := []Candidate{
		crashCandidate(3, now.Add(-60*24*time.Hour)),
		crashCandidate(9, now), // newer: never the original
		{
			Number: 4, Body: "", Merged: false, Author: "", Title: "docs: update README",
			Files: []string{"README.md"}, CreatedAt: now.Add(-60 * 24 * time.Hour),
		},
	}
	f := newFakeDecide(fixtureBug, map[string]float64{questionDuplicate: 0.92})

	p, err := Analyze(context.Background(), c, snapshot(func(s *Snapshot) { s.Others = others }), f.decide, "k")
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(p.DuplicateOf, []int{3}) || !slices.Contains(p.HostLabels, "status: duplicate") {
		t.Fatalf("duplicate not flagged: %+v", p)
	}

	if slices.Contains(f.seen, "dup_9") || slices.Contains(f.seen, "dup_4") {
		t.Fatalf("asked about a newer or unrelated PR: %v", f.seen)
	}

	if !strings.Contains(p.DuplicateComment, "#3") || !slices.Contains(p.Required(), ActionDupe) {
		t.Fatalf("comment or required action missing: %+v", p)
	}

	f = newFakeDecide(fixtureBug, map[string]float64{questionDuplicate: 0.3})

	p, _ = Analyze(context.Background(), c, snapshot(func(s *Snapshot) { s.Others = others }), f.decide, "k")
	if len(p.DuplicateOf) > 0 {
		t.Fatalf("flagged below threshold: %v", p.DuplicateOf)
	}
}

func TestDuplicatesRequireLabel(t *testing.T) {
	t.Parallel()

	c := testConfig(t)
	for i, l := range c.Labels {
		if l.Role == RoleDuplicate {
			c.Labels[i].Role = ""
		}
	}

	err := c.validate()
	if err == nil {
		t.Fatal("duplicates.enabled without a duplicate label validated")
	}
}

func TestSummarizeChecks(t *testing.T) {
	t.Parallel()

	completed := func(name, conclusion string) CheckRun {
		return CheckRun{Name: name, Status: "completed", Conclusion: conclusion, CompletedAt: time.Now()}
	}
	running := func(name string) CheckRun {
		return CheckRun{Name: name, Status: "in_progress", Conclusion: "", CompletedAt: time.Time{}}
	}
	external := func(state string) []CommitStatus {
		return []CommitStatus{{Context: "ext", State: state, UpdatedAt: time.Time{}}}
	}

	passed := completed("a", CISuccess)
	for _, tc := range []struct {
		runs []CheckRun
		st   []CommitStatus
		want string
	}{
		{nil, nil, CINone},
		{[]CheckRun{passed, completed("b", "skipped")}, nil, CISuccess},
		{[]CheckRun{running("a")}, nil, CIPending},
		{[]CheckRun{passed}, external(CIPending), CIPending},
		{[]CheckRun{completed(fixtureLint, CIFailure), running("b")}, nil, CIFailure},
		{nil, external("error"), CIFailure},
	} {
		if got := summarizeChecks(tc.runs, tc.st); got.CI != tc.want {
			t.Errorf("summarizeChecks(%v, %v) = %q, want %q", tc.runs, tc.st, got.CI, tc.want)
		}
	}
}

func TestGraphQLBotLoginsMatchReviewBots(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	c.ReviewBots = []string{fixtureReviewBot}
	// GraphQL's shape: no [bot] suffix, __typename Bot.
	raw := thread(t, `{"isResolved":false,"isOutdated":false,"path":"x.go","comments":{"nodes":[
		{"author":{"login":"coderabbitai","__typename":"Bot"},"body":"Possible race here.",
		 "createdAt":"2026-10-01T00:00:00Z"}]}}`)

	threads := normalizeThreads([]Thread{raw})
	if got := threads[0].Comments.Nodes[0].Author.Login; got != fixtureReviewBot {
		t.Fatalf("login %q", got)
	}

	f := newFakeDecide(fixtureBug, map[string]float64{questionAuthor: 0.9})

	p, _ := Analyze(context.Background(), c, snapshot(func(s *Snapshot) {
		green(s)
		s.Graph.Threads = threads
	}), f.decide, "k")
	if p.Status != RoleAwaitingAuthor {
		t.Fatalf("GraphQL-shaped bot thread ignored: status %q, reasons %v", p.Status, p.Reasons)
	}
	// A human named like a bot is left alone.
	h := thread(t, `{"isResolved":false,"comments":{"nodes":[
		{"author":{"login":"alice","__typename":"User"},"body":"x",
		 "createdAt":"2026-10-01T00:00:00Z"}]}}`)
	if got := normalizeThreads([]Thread{h})[0].Comments.Nodes[0].Author.Login; got != fixtureAlice {
		t.Fatalf("user login changed to %q", got)
	}
}

func TestOneDecisionCallPerPR(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	c.ReviewBots = []string{fixtureReviewBot}
	now := time.Now()
	f := newFakeDecide(fixtureBug, map[string]float64{
		questionAuthor: 0.9, questionHarmful: 0.01,
		questionObfuscated: 0.01, questionDuplicate: 0.95,
	})

	p, err := Analyze(context.Background(), c, snapshot(func(s *Snapshot) {
		pendingCI(s)
		s.IssueComments = []Comment{planComment(1, fixtureMaint, "Please add a test.", now.Add(-time.Hour))}
		s.Others = []Candidate{crashCandidate(3, now.Add(-60*24*time.Hour))}
	}), f.decide, "k")
	if err != nil {
		t.Fatal(err)
	}

	if f.calls != 1 {
		t.Fatalf("%d decision calls, want 1", f.calls)
	}

	for _, q := range []string{
		GroupType, ClosePromotional, questionAuthor, questionHarmful,
		questionObfuscated, questionDuplicate,
	} {
		if !slices.Contains(f.seen, q) {
			t.Errorf("question %q not asked; asked %v", q, f.seen)
		}
	}

	for _, sec := range []string{
		"## Pull request under triage", "## Open messages to the author", "## Earlier pull requests",
	} {
		if !strings.Contains(f.state, sec) {
			t.Errorf("state lacks section %q", sec)
		}
	}

	if p.Status != RoleAwaitingAuthor || len(p.ApproveRuns) != 1 || !slices.Equal(p.DuplicateOf, []int{3}) {
		t.Fatalf("answers not all applied: status=%q approve=%v dup=%v", p.Status, p.ApproveRuns, p.DuplicateOf)
	}
}

func TestOneDecisionCallPerPromotionalPR(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	c.ReviewBots = []string{fixtureReviewBot}
	now := time.Now()
	// A promotional close still makes one call and ignores the CI and duplicate answers.
	f := newFakeDecide("type: documentation", map[string]float64{
		ClosePromotional: 0.99, questionHarmful: 0.01,
		questionObfuscated: 0.01, questionDuplicate: 0.95,
	})

	p, _ := Analyze(context.Background(), c, snapshot(func(s *Snapshot) {
		pendingCI(s)
		s.Others = []Candidate{crashCandidate(3, now.Add(-60*24*time.Hour))}
	}), f.decide, "k")
	if f.calls != 1 || p.Close != ClosePromotional || len(p.ApproveRuns) > 0 || len(p.DuplicateOf) > 0 {
		t.Fatalf("closing PR: calls=%d close=%q approve=%v dup=%v", f.calls, p.Close, p.ApproveRuns, p.DuplicateOf)
	}
}

func TestPlanTypeSelection(t *testing.T) {
	t.Parallel()
	c := testConfig(t)

	for _, tc := range []struct {
		labels []string
		want   string
	}{
		{nil, fixtureEnhancement},
		{[]string{"type: retired"}, fixtureEnhancement},
		{[]string{fixtureChore}, fixtureChore},
		{[]string{fixtureChore, fixtureBug}, fixtureBug},
		{[]string{fixtureBug, fixtureChore}, fixtureBug},
	} {
		s := snapshot(nil)
		for _, name := range tc.labels {
			s.PR.Labels = append(s.PR.Labels, struct {
				Name string `json:"name"`
			}{name})
		}

		f := newFakeDecide(fixtureEnhancement, nil)

		p, err := Analyze(context.Background(), c, s, f.decide, "k")
		if err != nil {
			t.Fatal(err)
		}

		if p.Type != tc.want ||
			(p.CurrentType == "" && p.ProposedType != f.typ) ||
			(p.CurrentType != "" && slices.Contains(f.seen, GroupType)) {
			t.Errorf("labels %v: type %q, proposal %q; want %q, %q", tc.labels, p.Type, p.ProposedType, tc.want, f.typ)
		}
	}

	f := newFakeDecide(c.RoleLabel(RoleAwaitingReview), nil)

	_, err := Analyze(context.Background(), c, snapshot(nil), f.decide, "k")
	if err == nil {
		t.Fatal("accepted a status label as the type")
	}
}

func TestPlanAreaPaths(t *testing.T) {
	t.Parallel()

	st, err := loadWith(t, twoRepos+`
      - {name: docs, group: area, paths: ["docs/**", "**/*.md"]}
      - {name: api, group: area, paths: ["api/**"]}
      - {name: legacy, group: area}
      - {name: web, group: area, paths: ["web/*"]}`)
	if err != nil {
		t.Fatal(err)
	}

	s := snapshot(nil)
	names := []string{"api/v1/server.go", "docs/help.md", "README.md", "web/src/main.js"}

	s.Files = make([]File, len(names))
	for i, name := range names {
		s.Files[i].Filename = name
	}

	f := newFakeDecide("bug", nil)

	p, err := Analyze(context.Background(), st.Repos[1], s, f.decide, "k")
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(p.Areas, []string{fixtureDocs, "api"}) {
		t.Fatalf("areas %v, want docs and api once each in config order", p.Areas)
	}
}

func TestInvalidAreaPaths(t *testing.T) {
	t.Parallel()

	for _, label := range []string{
		`{name: docs, group: area, paths: ["docs/["]}`,
		`{name: chore, group: type, paths: ["docs/**"]}`,
	} {
		_, err := loadWith(t, twoRepos+"\n      - "+label)
		if err == nil || !strings.Contains(err.Error(), "paths") {
			t.Errorf("label %s: expected paths error, got %v", label, err)
		}
	}
}

func TestNoInferenceForKnownTypeWithoutSemanticQuestions(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	s := snapshot(nil)
	s.PR.User = User{Login: "bot[bot]", Type: "Bot"}
	s.PR.Labels = append(s.PR.Labels, struct {
		Name string `json:"name"`
	}{fixtureChore})

	p, err := Analyze(t.Context(), c, s, nil, "offline")
	if err != nil || p.Type != fixtureChore {
		t.Fatalf("offline plan %+v: %v", p, err)
	}
}

func TestReplayReevaluatesPolicy(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	s := snapshot(nil)
	s.Merge.Conflict = true
	s.PrevAwaitingSince = time.Now().Add(-10 * 24 * time.Hour)
	st := openCacheStore(t, ":memory:")
	f := newFakeDecide(fixtureBug, map[string]float64{ClosePromotional: 0.89999})

	p, err := Analyze(t.Context(), c, s, st.CachedDecide(c.DecisionModel, f.decide), "fresh")
	if err != nil || p.Close != "" || !p.Nudge {
		t.Fatalf("first plan: %+v %v", p, err)
	}

	replay := st.CachedDecide(c.DecisionModel, nil)
	assertStableReplay(t, c, s, replay, p)
	c.Promotional.CloseThreshold = 0.89

	q, err := Analyze(t.Context(), c, s, replay, "updated")
	if err != nil || q.Close != ClosePromotional || q.Nudge || f.calls != 1 {
		t.Fatalf("new policy: %+v %v", q, err)
	}
}

func assertStableReplay(t *testing.T, c *Config, s *Snapshot, replay DecideFunc, p *Plan) {
	t.Helper()

	for range 10 {
		q, err := Analyze(t.Context(), c, s, replay, "another")
		if err != nil ||
			!slices.Equal(p.Required(), q.Required()) ||
			planSummary(p) != planSummary(q) ||
			nudgeMessage(p) != nudgeMessage(q) {
			t.Fatalf("replay %+v: %v", q, err)
		}
	}
}
