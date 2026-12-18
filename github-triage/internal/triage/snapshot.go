package triage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Markers tag the bot's own comments, so a repeated action can see that it
// already happened, and so the bot's comments are told apart from a human's
// even when the token belongs to a maintainer's own account.
const (
	markerPrefix           = "<!-- github-triage:"
	MarkerNudge            = "<!-- github-triage:nudge -->"
	MarkerClosePromotional = "<!-- github-triage:close-promotional -->"
	MarkerCloseNoIssue     = "<!-- github-triage:close-no-issue -->"
	MarkerDuplicate        = "<!-- github-triage:duplicate -->"
)

// Snapshot is everything the policy reads about one PR.
type Snapshot struct {
	Self           string
	PR             *PR
	Files          []File
	IssueComments  []Comment
	ReviewComments []Comment
	Reviews        []Review
	Graph          *PRGraph
	PendingRuns    []WorkflowRun
	Merge          MergeState
	// PrevAwaitingSince is when the last triage saw the author's turn
	// begin, so a wait for a merge-conflict fix keeps its start time.
	PrevAwaitingSince time.Time
	// Others are the PRs a duplicate check compares against.
	Others []Candidate
}

// Fetch reads a PR's full snapshot, and the duplicate pool when duplicate
// detection is on.
func Fetch(ctx context.Context, c *Config, g *GitHub, n int) (*Snapshot, error) {
	self, err := g.Self(ctx)
	if err != nil {
		return nil, err
	}

	s := new(Snapshot)
	s.Self = self

	s.PR, err = g.GetPR(ctx, n)
	if err != nil {
		return nil, err
	}

	s.Files, err = g.Files(ctx, n)
	if err != nil {
		return nil, err
	}

	s.IssueComments, err = g.IssueComments(ctx, n)
	if err != nil {
		return nil, err
	}

	s.ReviewComments, err = g.ReviewComments(ctx, n)
	if err != nil {
		return nil, err
	}

	s.Reviews, err = g.Reviews(ctx, n)
	if err != nil {
		return nil, err
	}

	s.Graph, err = g.Graph(ctx, n)
	if err != nil {
		return nil, err
	}

	err = s.fetchHead(ctx, c, g)
	if err != nil {
		return nil, err
	}

	return s, nil
}

// IsOwn reports whether a comment is one the triage posted.
func IsOwn(self string, cm Comment) bool {
	return cm.User.Login == self && strings.Contains(cm.Body, markerPrefix)
}

// digest uses JSON framing so user text cannot mimic field separators.
func digest(v any) string {
	data, err := json.Marshal(v)
	if err != nil { // e.g. a non-finite threshold in the configuration
		data = []byte(fmt.Sprintf("%#v", v))
	}

	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:16])
}

// policyDigest excludes scheduling and execution mode. A dry-to-live
// transition has its own check in prepareRepo. JSON skips derived indexes.
func policyDigest(c *Config) string {
	policy := *c
	policy.MaxPRsPerPoll = 0
	policy.DryRun = false

	return digest(policy)
}

// activityKey also invalidates cached comments when the policy changes:
// review_bots controls which authors count, and self identifies our writes.
func activityKey(c *Config, self string, pr *PR) string {
	var labels []string

	for _, l := range pr.LabelNames() {
		if containsFold(c.ExemptLabels, l) {
			labels = append(labels, l)
		}
	}

	sort.Strings(labels)

	return digest([]any{
		policyDigest(c), self, pr.Head.SHA, pr.Title, pr.Body, pr.Draft,
		pr.Base.Ref, pr.User, pr.AuthorAssociation, labels,
	})
}

func ignoredBot(c *Config, u User) bool {
	return IsBot(u.Login, u.Type) && !c.IsReviewBot(u.Login)
}

// Fingerprint covers policy and PR activity, including edits and dismissed
// reviews. Ignore our marked comments, unrelated bots and managed labels.
func Fingerprint(c *Config, self string, pr *PR, comments []Comment, reviews []Review) string {
	var entries []string

	for _, cm := range comments {
		if !IsOwn(self, cm) && !ignoredBot(c, cm.User) {
			entries = append(entries, "c"+digest(cm))
		}
	}

	for _, r := range reviews {
		if !ignoredBot(c, r.User) {
			entries = append(entries, "r"+digest(r))
		}
	}

	sort.Strings(entries)

	return activityKey(c, self, pr) + ":" + digest(entries)
}

// liveFingerprint covers inputs that can change without moving updated_at.
// Sort the sets, but preserve reply order within each thread.
func liveFingerprint(c *Config, graph *PRGraph, pending []WorkflowRun) string {
	var entries []string

	if graph != nil {
		for _, li := range graph.ClosingIssues {
			entries = append(entries, "i"+digest(li))
		}

		for _, th := range graph.Threads {
			nodes := th.Comments.Nodes
			th.Comments.Nodes = nil

			for _, node := range nodes {
				if a := node.Author; a != nil && ignoredBot(c, User{Login: a.Login, Type: a.Typename}) {
					continue
				}

				th.Comments.Nodes = append(th.Comments.Nodes, node)
			}

			if len(nodes) == 0 || len(th.Comments.Nodes) > 0 {
				entries = append(entries, "t"+digest(th))
			}
		}
	}

	for _, run := range pending {
		entries = append(entries, fmt.Sprintf("a%d", run.ID))
	}

	sort.Strings(entries)

	return digest(entries)
}

// Combine joins activity with CI and conflicts.
func Combine(activity string, m MergeState) string { return activity + "|" + m.Key() }

// Fingerprint of a full snapshot, including CI and conflicts.
func (s *Snapshot) Fingerprint(c *Config) string {
	all := append(append([]Comment{}, s.IssueComments...), s.ReviewComments...)

	return s.combinedFingerprint(c, Fingerprint(c, s.Self, s.PR, all, s.Reviews))
}

// DiffText returns the changed files and their patches, up to limit bytes,
// and whether everything fit. A file GitHub sends without a patch (binary
// or too large) counts as not fitting.
func (s *Snapshot) DiffText(limit int) (string, bool) {
	var b strings.Builder

	complete := len(s.Files) > 0 && len(s.Files) < 300 && len(s.Files) == s.PR.ChangedFiles

	for _, f := range s.Files {
		fmt.Fprintf(&b, "--- %s (%s, +%d -%d)\n", f.Filename, f.Status, f.Additions, f.Deletions)

		if f.Patch == "" {
			complete = false

			b.WriteString("[no patch available]\n")
		}

		if b.Len()+len(f.Patch) > limit {
			complete = false

			continue
		}

		b.WriteString(f.Patch)
		b.WriteString("\n")
	}

	out := b.String()
	if len(out) > limit {
		out, complete = out[:limit], false
	}

	return out, complete
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return s[:n] + "\n[truncated]"
}

func (s *Snapshot) combinedFingerprint(c *Config, activity string) string {
	return Combine(activity+":"+liveFingerprint(c, s.Graph, s.PendingRuns), s.Merge)
}

func (s *Snapshot) fetchHead(ctx context.Context, c *Config, g *GitHub) error {
	var err error

	if s.PR.State != prOpen || s.PR.Head.SHA == "" {
		return nil
	}

	s.PendingRuns, err = g.PendingApprovalRuns(ctx, s.PR.Head.SHA)
	if err != nil {
		return err
	}

	s.Merge, err = FetchMergeState(ctx, g, s.PR)
	if err != nil {
		return err
	}

	if c.Duplicates.Enabled {
		s.Others, err = FetchCandidates(ctx, c, g, s.PR)
	}

	return err
}
