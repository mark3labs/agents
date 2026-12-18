package triage

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"time"

	kit "github.com/mark3labs/kit/pkg/kit"
)

// Candidate is another PR a duplicate check compares against.
type Candidate struct {
	Number    int
	Title     string
	Body      string
	Files     []string
	CreatedAt time.Time
	Merged    bool
	Author    string
}

// The duplicate pool is at most this many PRs: the most recently updated
// open ones, then recently merged ones.
const maxPool = 40

func cachedFiles(ctx context.Context, g *GitHub, pr *PR) ([]string, error) {
	k := g.owner + "/" + g.name + "#" + itoa(pr.Number) + "@" + pr.Head.SHA
	g.filesMu.Lock()
	f, ok := g.filesCache[k]
	g.filesMu.Unlock()

	if ok {
		return f, nil
	}

	files, err := g.Files(ctx, pr.Number)
	if err != nil {
		return nil, err
	}

	for _, fl := range files {
		f = append(f, fl.Filename)
	}

	g.filesMu.Lock()
	g.filesCache[k] = f
	g.filesMu.Unlock()

	return f, nil
}

// FetchCandidates reads the pool of PRs a duplicate could match: other
// open PRs, and PRs merged in the last merged_lookback_days.
func FetchCandidates(ctx context.Context, c *Config, g *GitHub, self *PR) ([]Candidate, error) {
	open, err := g.OpenPRs(ctx)
	if err != nil {
		return nil, err
	}

	pool := make([]PR, 0, maxPool)
	for _, pr := range open {
		if pr.Number != self.Number && len(pool) < maxPool {
			pool = append(pool, pr)
		}
	}

	if days := c.Duplicates.MergedLookbackDays; days > 0 && len(pool) < maxPool {
		pool, err = appendMerged(ctx, g, pool, days)
		if err != nil {
			return nil, err
		}
	}

	return loadCandidates(ctx, g, pool)
}

func appendMerged(ctx context.Context, g *GitHub, pool []PR, days int) ([]PR, error) {
	closed, err := g.RecentlyClosedPRs(ctx)
	if err != nil {
		return nil, err
	}

	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	for _, pr := range closed {
		if pr.MergedAt != nil && pr.MergedAt.After(cutoff) && len(pool) < maxPool {
			pool = append(pool, pr)
		}
	}

	return pool, nil
}

func loadCandidates(ctx context.Context, g *GitHub, pool []PR) ([]Candidate, error) {
	out := make([]Candidate, 0, len(pool))

	for i := range pool {
		pr := &pool[i]

		files, err := cachedFiles(ctx, g, pr)
		if err != nil {
			return nil, err
		}

		out = append(out, Candidate{Number: pr.Number, Title: pr.Title, Body: pr.Body, Files: files,
			CreatedAt: pr.CreatedAt, Merged: pr.MergedAt != nil, Author: pr.User.Login})
	}

	return out, nil
}

var (
	reConventional = regexp.MustCompile(`^\s*[a-zA-Z]+(\([^)]*\))?!?:\s*`)
	reWord         = regexp.MustCompile(`[a-z0-9_]+`)
)

func stopword(word string) bool {
	switch word {
	case "the", "and", "for", "with", "from", "when", "into", "add", "fix", "use", "not", "don", "its", "this", "that":
		return true
	}

	return false
}

func titleWords(t string) map[string]bool {
	t = strings.ToLower(reConventional.ReplaceAllString(t, ""))
	out := map[string]bool{}

	for _, w := range reWord.FindAllString(t, -1) {
		if len(w) >= 3 && !stopword(w) {
			out[w] = true
		}
	}

	return out
}

func bodyRefs(body string) map[int]bool {
	out := map[int]bool{}

	for _, m := range reHashRef.FindAllStringSubmatch(body, -1) {
		n, err := strconv.Atoi(m[1])
		if err == nil {
			out[n] = true
		}
	}

	return out
}

func jaccard[K comparable](a, b map[K]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}

	inter := 0

	for k := range a {
		if b[k] {
			inter++
		}
	}

	return float64(inter) / float64(len(a)+len(b)-inter)
}

func set(xs []string) map[string]bool {
	out := map[string]bool{}
	for _, x := range xs {
		out[x] = true
	}

	return out
}

func sharedIssue(refs map[int]bool, other Candidate, number int) bool {
	for n := range bodyRefs(other.Body) {
		if refs[n] && n != other.Number && n != number {
			return true
		}
	}

	return false
}

// shortlist ranks candidates by cheap overlap: a shared issue reference,
// changed files and title words. Only those that overlap at all go to the
// decision model.
func shortlist(s *Snapshot, others []Candidate, limit int) []Candidate {
	const minOverlapScore = 0.2

	files := map[string]bool{}
	for _, f := range s.Files {
		files[f.Filename] = true
	}

	words := titleWords(s.PR.Title)

	refs := bodyRefs(s.PR.Body)
	for _, li := range s.Graph.ClosingIssues {
		refs[li.Number] = true
	}

	type scored struct {
		c     Candidate
		score float64
	}

	var ranked []scored

	for _, o := range others {
		// Only an older PR, or one already merged, can be the original.
		if !o.Merged && !o.CreatedAt.Before(s.PR.CreatedAt) {
			continue
		}

		score := jaccard(files, set(o.Files)) + jaccard(words, titleWords(o.Title))
		if sharedIssue(refs, o, s.PR.Number) {
			score += 2
		}

		if score >= minOverlapScore {
			ranked = append(ranked, scored{o, score})
		}
	}

	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score == ranked[j].score {
			return ranked[i].c.Number < ranked[j].c.Number
		}

		return ranked[i].score > ranked[j].score
	})

	out := make([]Candidate, min(len(ranked), limit))
	for i := range out {
		out[i] = ranked[i].c
	}

	return out
}

// duplicates asks whether the PR duplicates any shortlisted older or
// merged PR, and labels it for a human if so.
func duplicates(c *Config, s *Snapshot, p *Plan, b *batch) func(*kit.DecisionResult) {
	const (
		maxFiles         = 30
		maxBodyLength    = 600
		maxSectionLength = 12000
	)

	cands := shortlist(s, s.Others, c.Duplicates.MaxCandidates)
	if len(cands) == 0 {
		return func(*kit.DecisionResult) {}
	}

	var text strings.Builder

	for _, o := range cands {
		status := prOpen
		if o.Merged {
			status = "already merged"
		}

		files := o.Files
		if len(files) > maxFiles {
			files = append(files[:maxFiles:maxFiles],
				fmt.Sprintf("... and %d more", len(files)-maxFiles))
		}

		fmt.Fprintf(&text, "#%d (%s): %s\n%s\nFiles: %s\n\n",
			o.Number, status, o.Title, truncate(o.Body, maxBodyLength), strings.Join(files, ", "))
		b.ask(kit.BooleanQuestion(fmt.Sprintf("dup_%d", o.Number), fmt.Sprintf(
			"Does the pull request under triage make the same change or fix the same problem as earlier pull request #%d, "+
				"so that only one of them should be merged? Touching the same files for a different reason is not a duplicate.",
			o.Number)))
	}

	b.section("Earlier pull requests", truncate(text.String(), maxSectionLength))

	return func(res *kit.DecisionResult) {
		for _, o := range cands {
			// A refused or missing answer is not a duplicate: the check is advisory.
			a, err := res.Boolean(fmt.Sprintf("dup_%d", o.Number))
			if err != nil {
				continue
			}

			p.Probabilities[fmt.Sprintf("duplicate_of_%d", o.Number)] = round(a.Probability)
			if a.Probability >= c.Duplicates.Threshold {
				p.DuplicateOf = append(p.DuplicateOf, o.Number)
			}
		}

		p.applyDuplicateLabels(c)
	}
}

func (p *Plan) applyDuplicateLabels(c *Config) {
	if len(p.DuplicateOf) == 0 {
		return
	}

	refs := make([]string, len(p.DuplicateOf))
	for i, n := range p.DuplicateOf {
		refs[i] = "#" + itoa(n)
	}

	p.HostLabels = append(p.HostLabels, c.RoleLabel(RoleDuplicate))

	p.Reasons = append(p.Reasons,
		"Possible duplicate of "+strings.Join(refs, ", ")+": labelled for a maintainer to confirm.")
	if t := strings.TrimSpace(c.Duplicates.Comment); t != "" {
		p.DuplicateComment = strings.ReplaceAll(t, "{prs}", strings.Join(refs, ", ")) + "\n\n" + MarkerDuplicate
	}
}
