package triage

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mark3labs/bonnie"
	kit "github.com/mark3labs/kit/pkg/kit"
)

var errTypeDecision = errors.New("triage: type decision")

var errNoModel = errors.New("triage: no decision model is configured")

// Close reasons.
const (
	ClosePromotional   = "promotional"
	CloseNoLinkedIssue = "no_linked_issue"
)

// Action kinds the store records and the executor checks.
const (
	ActionLabels  = "labels"
	ActionClose   = "close"
	ActionApprove = "approve_ci"
	ActionNudge   = "nudge"
	ActionDupe    = "flag_duplicate"
	ActionFinish  = "finish"
)

// Plan is what the policy requires for one PR at one head commit. The executor
// refuses any close, CI approval or nudge the plan does not contain.
type Plan struct {
	Policy        string `json:"policy"`
	DecisionModel string `json:"decision_model"`
	Repo          string `json:"repo"`
	Number        int    `json:"number"`
	Title         string `json:"title"`
	Author        string `json:"author"`
	HeadSHA       string `json:"head_sha"`
	Fingerprint   string `json:"fingerprint"`
	Draft         bool   `json:"draft"`
	DryRun        bool   `json:"dry_run"`

	Exempt string `json:"exempt,omitempty"`

	// HostLabels are the status and triage labels the policy sets.
	HostLabels []string `json:"host_labels"`
	// Type and Areas are the final label selections. Existing areas are
	// never removed, even if they no longer match the changed files.
	Type  string   `json:"type"`
	Areas []string `json:"areas,omitempty"`
	// ProposedType is the decision model's type label; CurrentType is the
	// type label already on the PR, if any.
	ProposedType string             `json:"proposed_type"`
	CurrentType  string             `json:"current_type,omitempty"`
	TypeScores   map[string]float64 `json:"type_scores,omitempty"`
	CurrentAreas []string           `json:"current_areas,omitempty"`

	// Status is RoleAwaitingAuthor, RoleAwaitingReview, RoleReadyForReview
	// or empty (draft or closing).
	Status        string `json:"status,omitempty"`
	AwaitingSince string `json:"awaiting_since,omitempty"`
	Nudge         bool   `json:"nudge,omitempty"`
	// LastNudge is when the bot last nudged for the current wait, if it has.
	LastNudge string `json:"last_nudge,omitempty"`

	Close        string `json:"close,omitempty"`
	CloseComment string `json:"close_comment,omitempty"`

	LinkedIssues []string `json:"linked_issues,omitempty"`

	// DuplicateOf lists older or merged PRs this one likely duplicates.
	DuplicateOf      []int  `json:"duplicate_of,omitempty"`
	DuplicateComment string `json:"duplicate_comment,omitempty"`

	// CI is the head commit's checks and mergeability.
	CI MergeState `json:"ci_state"`

	PendingRuns []int64 `json:"pending_ci_runs,omitempty"`
	ApproveRuns []int64 `json:"approve_ci_runs,omitempty"`

	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	Reasons       []string           `json:"reasons"`
}

// Required lists the actions the run must record before it may finish.
func (p *Plan) Required() []string {
	req := []string{ActionLabels}
	if p.Close != "" {
		req = append(req, ActionClose)
	}

	if len(p.ApproveRuns) > 0 {
		req = append(req, ActionApprove)
	}

	if p.Nudge {
		req = append(req, ActionNudge)
	}

	if p.DuplicateComment != "" {
		req = append(req, ActionDupe)
	}

	return req
}

// DecideFunc supplies structured answers for one batch.
type DecideFunc func(context.Context, bonnie.DecisionRequest) (*kit.DecisionResult, error)

// Analyze turns a snapshot into a plan. keyPrefix makes each decision call
// idempotent within the scheduled run, so a recovered turn gets the
// journalled answer instead of a fresh one.
func Analyze(ctx context.Context, c *Config, s *Snapshot, decide DecideFunc, keyPrefix string) (*Plan, error) {
	p := newPlan(c, s)

	// Every question for this PR goes into one decision call. Each part adds
	// its section of the state and its questions, and returns how to apply
	// the answers; the answers are applied in order afterwards. Questions
	// whose answers turn out not to matter (CI and duplicates on a PR that
	// gets closed) cost nothing extra in the same call.
	b := new(batch)
	ci := prepareCI(c, s)
	b.section("Pull request under triage", prSection(c, s, ci))
	applyClassify := classify(c, p, b)
	applyAwaiting := awaiting(c, s, p, b)
	applyCI := ciGate(c, s, p, b, ci)

	applyDupes := func(*kit.DecisionResult) {}
	if shouldCheckDuplicates(c, s) {
		applyDupes = duplicates(c, s, p, b)
	}

	res, err := b.run(ctx, decide, keyPrefix)
	if err != nil {
		return nil, err
	}

	err = applyClassify(res)
	if err != nil {
		return nil, err
	}

	if p.needsLinkedIssueCheck(c) {
		err = linkedIssue(ctx, c, s, p)
		if err != nil {
			return nil, err
		}
	}

	if p.Close == "" {
		err = applyAwaiting(res)
		if err != nil {
			return nil, err
		}
	}

	applyCI(res)

	if p.Close == "" {
		applyDupes(res)
	}

	p.finalizeLabels(c)

	return p, nil
}

func newPlan(c *Config, s *Snapshot) *Plan {
	pr := s.PR
	p := new(Plan)
	p.Repo = c.Repo
	p.Number = pr.Number
	p.Title = pr.Title
	p.Author = pr.User.Login
	p.HeadSHA = pr.Head.SHA
	p.Fingerprint = s.Fingerprint(c)
	p.Draft = pr.Draft
	p.DryRun = c.DryRun
	p.Probabilities = make(map[string]float64)
	p.CI = s.Merge
	// Config order breaks ties if the PR has more than one type.
	current := pr.LabelNames()

	for _, l := range c.Labels {
		switch l.Group {
		case GroupType:
			if p.CurrentType == "" && slices.Contains(current, l.Name) {
				p.CurrentType = l.Name
			}
		case GroupArea:
			if slices.Contains(current, l.Name) {
				p.CurrentAreas = append(p.CurrentAreas, l.Name)
			}

			if matchesArea(l.Paths, s.Files) {
				p.Areas = append(p.Areas, l.Name)
			}
		}
	}

	for _, r := range s.PendingRuns {
		p.PendingRuns = append(p.PendingRuns, r.ID)
	}

	slices.Sort(p.PendingRuns)
	p.Exempt = exemption(c, s, current)

	return p
}

func exemption(c *Config, s *Snapshot, current []string) string {
	pr := s.PR

	switch {
	case IsBot(pr.User.Login, pr.User.Type):
		return "author is a bot"
	case (c.ExemptMaintainers == nil || *c.ExemptMaintainers) && c.IsMaintainer(pr.User.Login, pr.AuthorAssociation):
		return "author is a maintainer"
	case containsFold(c.ExemptAuthors, pr.User.Login):
		return "author is in exempt_authors"
	}

	var reason string

	for _, l := range current {
		if containsFold(c.ExemptLabels, l) {
			reason = "PR has exempt label " + l
		}
	}

	return reason
}

func (p *Plan) needsLinkedIssueCheck(c *Config) bool {
	return p.Close == "" && p.Exempt == "" && c.LinkedIssue.Enabled
}

func shouldCheckDuplicates(c *Config, s *Snapshot) bool {
	pr := s.PR

	return c.Duplicates.Enabled && !IsBot(pr.User.Login, pr.User.Type)
}

func (p *Plan) finalizeLabels(c *Config) {
	if p.Status != "" && p.Close == "" {
		p.HostLabels = append(p.HostLabels, c.RoleLabel(p.Status))
	}

	switch p.Close {
	case ClosePromotional:
		p.HostLabels = append(p.HostLabels, c.RoleLabel(RoleClosedPromotional))
		p.CloseComment = strings.TrimSpace(c.Promotional.Comment) + "\n\n" + MarkerClosePromotional
	case CloseNoLinkedIssue:
		p.HostLabels = append(p.HostLabels, c.RoleLabel(RoleClosedNoIssue))
		p.CloseComment = strings.TrimSpace(c.LinkedIssue.Comment) + "\n\n" + MarkerCloseNoIssue
	}

	sort.Strings(p.HostLabels)
}

func (b *batch) run(ctx context.Context, decide DecideFunc, keyPrefix string) (*kit.DecisionResult, error) {
	if len(b.questions) == 0 {
		return new(kit.DecisionResult), nil
	}

	if decide == nil {
		return nil, errNoModel
	}

	res, err := decide(ctx, b.request(key(keyPrefix, "decide")))
	if err != nil {
		return nil, fmt.Errorf("triage: decision: %w", err)
	}

	return res, nil
}

func matchesArea(paths []string, files []File) bool {
	for _, pattern := range paths {
		for _, file := range files {
			if globMatch(pattern, file.Filename) {
				return true
			}
		}
	}

	return false
}

// batch collects the sections of one decision state and its questions.
type batch struct {
	sections  []string
	questions []kit.DecisionQuestion
}

func (b *batch) section(title, body string) {
	b.sections = append(b.sections, "## "+title+"\n\n"+body)
}

func (b *batch) ask(q ...kit.DecisionQuestion) { b.questions = append(b.questions, q...) }

func (b *batch) request(key string) bonnie.DecisionRequest {
	var req bonnie.DecisionRequest

	req.State.Text = strings.Join(b.sections, "\n\n")
	req.Questions = b.questions
	req.Key = key

	return req
}

const (
	diffExcerptBytes    = 8000
	prBodyBytes         = 3000
	reviewMessagesBytes = 12000
	reviewMessageBytes  = 2000
)

// prSection describes the PR. When CI may be approved, it carries the
// complete diff the safety questions need; otherwise an excerpt.
func prSection(c *Config, s *Snapshot, ci ciPrep) string {
	pr := s.PR

	diff := ci.diff
	if !ci.ask {
		diff, _ = s.DiffText(diffExcerptBytes)
	}

	return fmt.Sprintf("Repository: %s\nNumber: #%d\nTitle: %s\nAuthor: %s (%s)\n\n"+
		"Description:\n%s\n\nChanged files and diff:\n%s",
		c.Repo, pr.Number, pr.Title, pr.User.Login, strings.ToLower(pr.AuthorAssociation),
		truncate(pr.Body, prBodyBytes), diff)
}

// classify asks whether the PR is promotional and what type it is.
func classify(c *Config, p *Plan, b *batch) func(*kit.DecisionResult) error {
	labels := c.TypeLabels()

	opts := make([]kit.DecisionOption, 0, len(labels))
	for _, l := range labels {
		opts = append(opts, kit.DecisionOption{Name: l.Name, Description: l.Description})
	}

	p.Type = p.CurrentType
	if len(opts) == 1 {
		p.Type = opts[0].Name
	}

	if p.Type == "" {
		b.ask(kit.ChoiceQuestion("type", "Which kind of change is the pull request under triage?", opts...))
	}

	if p.Exempt == "" {
		b.ask(kit.BooleanQuestion("promotional",
			"Is the pull request under triage promotional or spam rather than a genuine contribution? "+
				"Promotional means it mainly advertises a product, service, website, course, company or the author's own project, "+
				"adds marketing, affiliate, SEO or sponsor links, or makes a trivial or meaningless "+
				"change to get a link or profile into the repository. "+
				"A real fix, feature, documentation improvement or dependency update is not promotional, even if it is small."))
	}

	return func(res *kit.DecisionResult) error {
		err := applyType(c, p, res)
		if err != nil {
			return err
		}

		if p.Exempt != "" {
			p.Reasons = append(p.Reasons, "Promotional and linked-issue rules skipped: "+p.Exempt+".")

			return nil
		}

		a, err := res.Boolean("promotional")
		if err != nil {
			return fmt.Errorf("triage: promotional decision: %w", err)
		}

		p.Probabilities["promotional"] = round(a.Probability)

		switch {
		case a.Probability >= c.Promotional.CloseThreshold:
			p.Close = ClosePromotional
			p.Reasons = append(p.Reasons, fmt.Sprintf("P(promotional)=%.2f is at or above %.2f: close.",
				a.Probability, c.Promotional.CloseThreshold))
		case a.Probability >= c.Promotional.LabelThreshold:
			p.HostLabels = append(p.HostLabels, c.RoleLabel(RolePossibleSpam))
			p.Reasons = append(p.Reasons, fmt.Sprintf("P(promotional)=%.2f is borderline: label %s for a human.",
				a.Probability, c.RoleLabel(RolePossibleSpam)))
		}

		return nil
	}
}

func applyType(c *Config, p *Plan, res *kit.DecisionResult) error {
	if p.Type != "" {
		return nil
	}

	t, err := res.Choice("type")
	if err != nil {
		return fmt.Errorf("triage: type decision: %w", err)
	}

	p.ProposedType = t.Choice

	if l, ok := c.Label(t.Choice); !ok || l.Group != GroupType {
		return fmt.Errorf("%w: %q is not a configured type label", errTypeDecision, t.Choice)
	}

	p.Type = t.Choice

	p.TypeScores = map[string]float64{}
	for _, d := range t.Distribution {
		p.TypeScores[d.Name] = round(d.Probability)
	}

	return nil
}

var (
	reHashRef = regexp.MustCompile(`(?:^|[^\w/#&])#(\d{1,7})\b`)
	reRepoRef = regexp.MustCompile(`\b([\w.-]+/[\w.-]+)#(\d{1,7})\b`)
	reURLRef  = regexp.MustCompile(`https?://github\.com/([\w.-]+/[\w.-]+)/issues/(\d{1,7})\b`)
)

// linkedIssue applies the linked-issue rule.
func linkedIssue(ctx context.Context, c *Config, s *Snapshot, p *Plan) error {
	if s.PR.Draft {
		p.Reasons = append(p.Reasons, "Linked-issue rule waits until the PR is ready for review.")

		return nil
	}

	for _, li := range s.Graph.ClosingIssues {
		p.LinkedIssues = append(p.LinkedIssues, li.Repository.NameWithOwner+"#"+itoa(li.Number))
	}

	if len(p.LinkedIssues) == 0 && c.LinkedIssue.AcceptMentions {
		refs, err := mentionedIssues(ctx, c, s)
		if err != nil {
			return err
		}

		p.LinkedIssues = refs
	}

	if len(p.LinkedIssues) > 0 {
		p.Reasons = append(p.Reasons, "Linked issue: "+strings.Join(p.LinkedIssues, ", ")+".")

		return nil
	}

	p.Close = CloseNoLinkedIssue
	p.Reasons = append(p.Reasons, "No linked or referenced issue: close (linked_issue.enabled).")

	return nil
}

// mentionedIssues finds issue references in the PR body. Same-repository
// numbers are checked to be issues, not PRs; other repositories count only
// as explicit /issues/ URLs or owner/name#n references.
func mentionedIssues(ctx context.Context, c *Config, s *Snapshot) ([]string, error) {
	local, out := issueReferences(c.Repo, s.PR.Body)

	g, err := ClientFor(c)
	if err != nil {
		return nil, err
	}

	for i, n := range local {
		if i >= 5 || n == s.PR.Number {
			continue
		}

		ok, err := g.IsIssue(ctx, n)
		if err != nil {
			return nil, err
		}

		if ok {
			out = append(out, c.Repo+"#"+itoa(n))
		}
	}

	return out, nil
}

func issueReferences(repoName, body string) ([]int, []string) {
	seen := map[string]bool{}

	var (
		local []int
		out   []string
	)

	add := func(repo string, n int) {
		key := repo + "#" + itoa(n)
		if seen[key] {
			return
		}

		seen[key] = true

		if strings.EqualFold(repo, repoName) {
			local = append(local, n)
		} else {
			out = append(out, key)
		}
	}

	for _, m := range reURLRef.FindAllStringSubmatch(body, -1) {
		n, _ := strconv.Atoi(m[2])
		add(m[1], n)
	}

	for _, m := range reRepoRef.FindAllStringSubmatch(body, -1) {
		n, _ := strconv.Atoi(m[2])
		add(m[1], n)
	}

	for _, m := range reHashRef.FindAllStringSubmatch(body, -1) {
		n, _ := strconv.Atoi(m[1])
		add(repoName, n)
	}

	return local, out
}

// awaiting sets the PR's status. It waits on its author when it has merge
// conflicts, failing CI, changes requested, or a maintainer or review-bot
// request the author has not answered. Otherwise it waits on the
// maintainers: "awaiting review" when CI is not green yet or the author has
// asked a question no maintainer has answered, and "ready for review" (if
// that role is configured) when CI is green, it merges cleanly and nothing
// is open. An author's reply that only reports what changed leaves the PR
// ready for review. It also decides whether a nudge is due.
func awaiting(c *Config, s *Snapshot, p *Plan, b *batch) func(*kit.DecisionResult) error {
	pr := s.PR
	if pr.Draft {
		p.Reasons = append(p.Reasons, "Draft: no status label.")

		return func(*kit.DecisionResult) error { return nil }
	}

	author := pr.User.Login

	var w reviewActivity

	w.author = author
	w.since = lastAuthorActivity(s)
	w.collectComments(c, s)
	w.collectReviews(c, s)
	w.collectThreads(c, s)
	blocking := w.mergeBlockers(s)

	w.askAuthor(b)

	// What the author has said since a maintainer last spoke. A report of
	// what changed leaves the PR ready for review; a question keeps it
	// waiting for a maintainer's reply. It only matters when everything
	// else is clear, so it is only asked then.
	canBeReady := c.RoleLabel(RoleReadyForReview) != "" && s.Merge.Green()

	var said []string
	if canBeReady && !w.changesRequested {
		said = authorMessages(s, w.lastMaint)
	}

	if len(said) > 0 {
		b.section("Messages from the author", fmt.Sprintf(
			"Messages from the author (%s) that no maintainer has replied to:\n\n%s",
			author, truncate(strings.Join(said, "\n\n"), reviewMessagesBytes)))
		b.ask(kit.BooleanQuestion("awaiting_maintainer",
			"Do the messages in \"Messages from the author\" ask the maintainers a question, or ask them for a decision "+
				"or guidance, so that the author needs a reply before the pull request can move forward? A statement of "+
				"what was changed or fixed, an answer to an earlier question, thanks, or a request to review or take "+
				"another look are not."))
	}

	return func(res *kit.DecisionResult) error {
		waiting, err := w.awaitingAuthor(c, p, res, blocking)
		if err != nil {
			return err
		}

		if waiting {
			setAuthorWait(c, s, p, w.first)

			return nil
		}

		return w.setReviewStatus(c, s, p, res, canBeReady, len(said))
	}
}

func lastAuthorActivity(s *Snapshot) time.Time {
	pr := s.PR
	author := pr.User.Login
	// The author's latest activity: opening the PR, a commit, a comment or a review.
	since := pr.CreatedAt
	later := func(t time.Time) {
		if t.After(since) {
			since = t
		}
	}
	later(s.Graph.LastCommitAt)

	for _, cm := range append(append([]Comment{}, s.IssueComments...), s.ReviewComments...) {
		if cm.User.Login == author {
			later(cm.CreatedAt)
		}
	}

	for _, r := range s.Reviews {
		if r.User.Login == author {
			later(r.SubmittedAt)
		}
	}

	return since
}

type reviewActivity struct {
	author           string
	since            time.Time // latest author activity
	first            time.Time // start of the current wait on the author
	lastMaint        time.Time
	msgs             []string
	changesRequested bool
	botThreads       int
}

func (w *reviewActivity) mergeBlockers(s *Snapshot) []string {
	var blocking []string
	if s.Merge.Conflict {
		blocking = append(blocking, "it has merge conflicts with the base branch")

		w.waitFrom(s.PrevAwaitingSince)
		w.waitFrom(time.Now())
	}

	if s.Merge.CI == CIFailure {
		blocking = append(blocking, "CI is failing: "+strings.Join(s.Merge.Failing, ", "))
		w.waitFrom(s.Merge.FailedAt)
	}

	return blocking
}

func (w *reviewActivity) waitFrom(t time.Time) {
	if !t.IsZero() && (w.first.IsZero() || t.Before(w.first)) {
		w.first = t
	}
}

func (w *reviewActivity) note(t time.Time, who, kind, body string) {
	w.waitFrom(t)
	w.msgs = append(w.msgs, fmt.Sprintf("[%s] %s (%s):\n%s",
		t.Format(time.RFC3339), who, kind, truncate(body, reviewMessageBytes)))
}

func (w *reviewActivity) seenMaint(t time.Time) {
	if t.After(w.lastMaint) {
		w.lastMaint = t
	}
}

func (w *reviewActivity) isMaint(c *Config, login, assoc string) bool {
	return login != w.author && !IsBot(login, "") && c.IsMaintainer(login, assoc)
}

func (w *reviewActivity) collectComments(c *Config, s *Snapshot) {
	for _, cm := range s.IssueComments {
		if IsOwn(s.Self, cm) || !w.isMaint(c, cm.User.Login, cm.AuthorAssociation) {
			continue
		}

		w.seenMaint(cm.CreatedAt)

		if cm.CreatedAt.After(w.since) {
			w.note(cm.CreatedAt, cm.User.Login, "maintainer comment", cm.Body)
		}
	}
}

func (w *reviewActivity) collectReviews(c *Config, s *Snapshot) {
	for _, r := range s.Reviews {
		if !w.isMaint(c, r.User.Login, r.AuthorAssociation) {
			continue
		}

		w.seenMaint(r.SubmittedAt)

		if !r.SubmittedAt.After(w.since) {
			continue
		}

		if r.State == "CHANGES_REQUESTED" {
			w.changesRequested = true
		}

		if strings.TrimSpace(r.Body) != "" || r.State == "CHANGES_REQUESTED" {
			w.note(r.SubmittedAt, r.User.Login, "maintainer review "+strings.ToLower(r.State), r.Body)
		}
	}
}

func (w *reviewActivity) collectThreads(c *Config, s *Snapshot) {
	for _, th := range s.Graph.Threads {
		if !th.IsResolved && len(th.Comments.Nodes) > 0 {
			w.collectThread(c, th)
		}
	}
}

func (w *reviewActivity) collectThread(c *Config, th Thread) {
	nodes := th.Comments.Nodes

	head, last := nodes[0], nodes[len(nodes)-1]

	switch {
	case last.Author != nil && w.isMaint(c, last.Author.Login, last.AuthorAssociation):
		w.seenMaint(last.CreatedAt)

		if last.CreatedAt.After(w.since) {
			w.note(last.CreatedAt, last.Author.Login, "unresolved maintainer review thread on "+th.Path, last.Body)
		}
	case head.Author != nil && c.IsReviewBot(head.Author.Login) && !th.IsOutdated &&
		(last.Author == nil || last.Author.Login != w.author):
		// An automated finding the author has neither answered nor
		// made outdated with a new commit on those lines.
		w.botThreads++
		w.note(head.CreatedAt, head.Author.Login, "unresolved automated review thread on "+th.Path, head.Body)
	}
}

func authorMessages(s *Snapshot, lastMaint time.Time) []string {
	author := s.PR.User.Login

	var said []string

	say := func(t time.Time, kind, body string) {
		if t.After(lastMaint) && strings.TrimSpace(body) != "" {
			said = append(said, fmt.Sprintf("[%s] %s (%s):\n%s",
				t.Format(time.RFC3339), author, kind, truncate(body, reviewMessageBytes)))
		}
	}

	for _, cm := range s.IssueComments {
		if cm.User.Login == author && !IsOwn(s.Self, cm) {
			say(cm.CreatedAt, "comment", cm.Body)
		}
	}

	for _, cm := range s.ReviewComments {
		if cm.User.Login == author {
			say(cm.CreatedAt, "review thread reply", cm.Body)
		}
	}

	for _, r := range s.Reviews {
		if r.User.Login == author {
			say(r.SubmittedAt, "review", r.Body)
		}
	}

	return said
}

func (w *reviewActivity) needsAuthorDecision() bool { return !w.changesRequested && len(w.msgs) > 0 }

func (w *reviewActivity) awaitingAuthor(c *Config, p *Plan, res *kit.DecisionResult, blocking []string) (bool, error) {
	waiting := len(blocking) > 0

	for _, b := range blocking {
		p.Reasons = append(p.Reasons, "Waiting on the author: "+b+".")
	}

	switch {
	case w.changesRequested:
		waiting = true
		p.Probabilities["awaiting_author"] = 1
		p.Reasons = append(p.Reasons, "A maintainer requested changes after the author's last activity.")
	case w.needsAuthorDecision():
		a, err := res.Boolean("awaiting_author")
		if err != nil {
			return false, fmt.Errorf("triage: awaiting-author decision: %w", err)
		}

		p.Probabilities["awaiting_author"] = round(a.Probability)

		if a.Probability >= c.AwaitingAuthor.Threshold {
			waiting = true
		}

		p.Reasons = append(p.Reasons, fmt.Sprintf("P(awaiting author)=%.2f over %d open message(s), %d from review bots.",
			a.Probability, len(w.msgs), w.botThreads))
	}

	return waiting, nil
}

func (w *reviewActivity) setReviewStatus(
	c *Config, s *Snapshot, p *Plan, res *kit.DecisionResult,
	canBeReady bool,
	authorMessages int,
) error {
	if !w.lastMaint.IsZero() && w.since.After(w.lastMaint) {
		p.Reasons = append(p.Reasons, "The author responded after the last maintainer message.")
	}

	p.Status = RoleAwaitingReview

	if !canBeReady {
		if c.RoleLabel(RoleReadyForReview) != "" {
			p.Reasons = append(p.Reasons, fmt.Sprintf("Not ready for review yet: CI is %s.", s.Merge.CI))
		}

		return nil
	}

	if authorMessages > 0 {
		a, err := res.Boolean("awaiting_maintainer")
		if err != nil {
			return fmt.Errorf("triage: awaiting-maintainer decision: %w", err)
		}

		p.Probabilities["awaiting_maintainer"] = round(a.Probability)

		p.Reasons = append(p.Reasons, fmt.Sprintf("P(author awaits a maintainer reply)=%.2f over %d author message(s).",
			a.Probability, authorMessages))

		if a.Probability >= c.AwaitingReview.Threshold {
			return nil
		}
	}

	p.Status = RoleReadyForReview
	p.Reasons = append(p.Reasons, "CI is green, it merges cleanly and nothing is open.")

	return nil
}

func setAuthorWait(c *Config, s *Snapshot, p *Plan, first time.Time) {
	p.Status = RoleAwaitingAuthor

	if first.IsZero() {
		first = time.Now()
	}

	p.AwaitingSince = first.UTC().Format(time.RFC3339)

	days := c.AwaitingAuthor.NudgeAfterDays
	if days <= 0 || time.Since(first) < time.Duration(days)*24*time.Hour {
		return
	}

	for _, cm := range s.IssueComments {
		if cm.User.Login == s.Self && strings.Contains(cm.Body, MarkerNudge) && cm.CreatedAt.After(first) {
			p.LastNudge = cm.CreatedAt.UTC().Format(time.RFC3339)

			return // already nudged for this wait
		}
	}

	p.Nudge = true
	p.Reasons = append(p.Reasons, fmt.Sprintf("Waiting on the author for more than %d days: nudge once.", days))
}

// ciPrep is the deterministic half of the CI gate: whether the safety
// questions can be asked, and if not, why the runs need a human.
type ciPrep struct {
	ask    bool
	diff   string
	review string
}

func manualCI(reason string) ciPrep {
	return ciPrep{ask: false, diff: "", review: reason}
}

func prepareCI(c *Config, s *Snapshot) ciPrep {
	if len(s.PendingRuns) == 0 {
		return manualCI("")
	}

	if !c.CI.AutoApprove {
		return manualCI("ci.auto_approve is off.")
	}

	var blocked []string

	for _, f := range s.Files {
		if c.NeverApprove(f.Filename) || (f.PreviousFilename != "" && c.NeverApprove(f.PreviousFilename)) {
			blocked = append(blocked, f.Filename)
		}
	}

	if len(blocked) > 0 {
		return manualCI("touches " + strings.Join(blocked, ", ") + " (ci.never_approve_paths).")
	}

	diff, complete := s.DiffText(c.CI.MaxDiffBytes)
	if !complete {
		return manualCI(fmt.Sprintf("the diff is larger than ci.max_diff_bytes (%d) or has files without patches.",
			c.CI.MaxDiffBytes))
	}

	return ciPrep{ask: true, diff: diff, review: ""}
}

// ciGate decides which pending workflow runs to approve.
func ciGate(c *Config, s *Snapshot, p *Plan, b *batch, ci ciPrep) func(*kit.DecisionResult) {
	if ci.ask {
		b.ask(
			kit.BooleanQuestion("ci_harmful",
				"The pull request under triage comes from an outside contributor and wants to run this repository's CI. "+
					"Judging by its complete diff, could running it in CI be harmful? For example: reading or sending secrets, "+
					"tokens or environment variables; network calls to unknown hosts; downloading and running remote code; "+
					"crypto mining; changing build, install or test scripts to run unexpected commands; or abusing the CI runner."),
			kit.BooleanQuestion("ci_obfuscated",
				"Does the diff of the pull request under triage contain obfuscated, encoded, minified or otherwise "+
					"hard-to-read code or data whose purpose is unclear?"),
		)
	}

	return func(res *kit.DecisionResult) {
		if len(s.PendingRuns) == 0 || p.Close != "" {
			return
		}

		needsReview := func(why string) {
			p.HostLabels = append(p.HostLabels, c.RoleLabel(RoleCINeedsReview))
			p.Reasons = append(p.Reasons, "CI waits for approval and was not auto-approved: "+why)
		}
		if !ci.ask {
			needsReview(ci.review)

			return
		}

		harm, err1 := res.Boolean("ci_harmful")
		obf, err2 := res.Boolean("ci_obfuscated")

		err := errors.Join(err1, err2)
		if err != nil {
			// Fail closed: no answer, no approval.
			needsReview("the safety decision failed: " + err.Error())

			return
		}

		p.Probabilities["ci_harmful"] = round(harm.Probability)

		p.Probabilities["ci_obfuscated"] = round(obf.Probability)

		if harm.Probability >= c.CI.MaxRisk || obf.Probability >= c.CI.MaxRisk {
			needsReview(fmt.Sprintf("P(harmful)=%.2f, P(obfuscated)=%.2f, limit %.2f.",
				harm.Probability, obf.Probability, c.CI.MaxRisk))

			return
		}

		p.ApproveRuns = append(p.ApproveRuns, p.PendingRuns...)
		p.Reasons = append(p.Reasons, fmt.Sprintf("CI judged safe (P(harmful)=%.2f, P(obfuscated)=%.2f): approve %d run(s).",
			harm.Probability, obf.Probability, len(p.ApproveRuns)))
	}
}

// key builds a decision key; with no prefix the call is not keyed.
func key(prefix, name string) string {
	if prefix == "" {
		return ""
	}

	return prefix + ":" + name
}

func round(f float64) float64 {
	const (
		scale = 1000
		half  = 0.5
	)

	return float64(int(f*scale+half)) / scale
}

func (w *reviewActivity) askAuthor(b *batch) {
	if w.needsAuthorDecision() {
		b.section("Open messages to the author", fmt.Sprintf(
			"The author (%s) was last active at %s. Messages from maintainers and automated reviewers since then, "+
				"and review threads still open:\n\n%s",
			w.author, w.since.Format(time.RFC3339), truncate(strings.Join(w.msgs, "\n\n"), reviewMessagesBytes)))
		b.ask(kit.BooleanQuestion("awaiting_author",
			"Do the messages in \"Open messages to the author\" ask the pull request author a question, ask them to make "+
				"a change, or point out a problem they still have to fix, so that the next step is the author's? "+
				"Approval, thanks, optional nitpicks, or notes between maintainers are not."))
	}
}
