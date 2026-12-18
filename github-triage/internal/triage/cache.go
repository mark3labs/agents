package triage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/mark3labs/bonnie"
	kit "github.com/mark3labs/kit/pkg/kit"
)

var errCacheMiss = errors.New("triage: decision cache miss during replay")

// CachedDecide shares successful decisions across runs. A nil next allows
// replay only: a missing or invalid entry returns an error.
func (st *Store) CachedDecide(model string, next DecideFunc) DecideFunc {
	return func(ctx context.Context, req bonnie.DecisionRequest) (*kit.DecisionResult, error) {
		// Bonnie's key identifies a call within one run, not the model input.
		// Normalize a copy so next still gets the original request.
		input := req

		input.Key = ""
		if input.Model == "" {
			input.Model = model
		}

		data, err := json.Marshal(input)
		if err != nil {
			return nil, fmt.Errorf("triage: encode decision input: %w", err)
		}

		digest := sha256.Sum256(data)
		lock := &st.decisionLocks[int(digest[0])%len(st.decisionLocks)]
		lock.Lock()
		defer lock.Unlock()

		hit, err := st.cachedAnswer(ctx, digest, req.Questions)
		if !errors.Is(err, errCacheMiss) {
			return hit, err
		}

		if next == nil {
			return nil, errCacheMiss
		}

		result, err := next(ctx, req)
		if err != nil {
			return nil, err
		}

		err = validateDecision(req.Questions, result)
		if err != nil {
			return nil, err
		}
		// Store the typed result directly: JSON round-trips float64 values, unlike
		// the rounded scores used for display in a plan.
		data, err = json.Marshal(result)
		if err != nil {
			return nil, fmt.Errorf("triage: encode decision result: %w", err)
		}

		_, err = st.db.ExecContext(ctx, `INSERT INTO decision_cache (input_sha256,result) VALUES (?,?)
			ON CONFLICT(input_sha256) DO UPDATE SET result=excluded.result`, digest[:], string(data))
		if err != nil {
			return nil, fmt.Errorf("triage: write decision cache: %w", err)
		}

		return result, nil
	}
}

func (st *Store) cachedAnswer(
	ctx context.Context, digest [sha256.Size]byte, questions []kit.DecisionQuestion,
) (*kit.DecisionResult, error) {
	var raw string

	err := st.db.QueryRowContext(ctx, `SELECT result FROM decision_cache WHERE input_sha256=?`, digest[:]).Scan(&raw)
	if err == nil {
		// Treat corrupt or incompatible entries as misses and repair on success.
		var hit kit.DecisionResult
		if json.Unmarshal([]byte(raw), &hit) == nil && validateDecision(questions, &hit) == nil {
			return &hit, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("triage: read decision cache: %w", err)
	}

	return nil, errCacheMiss
}

func validateDecision(questions []kit.DecisionQuestion, result *kit.DecisionResult) error {
	if result == nil || len(questions) == 0 || len(result.Answers) != len(questions) {
		return fmt.Errorf("%w: incomplete answer set", kit.ErrInvalidDecisionResponse)
	}

	pending := make(map[string]kit.DecisionQuestion, len(questions))
	for _, q := range questions {
		pending[q.ID] = q
	}

	for _, a := range result.Answers {
		q, ok := pending[a.ID]
		if !ok || !validDecisionAnswer(q, a) {
			return fmt.Errorf("%w: question %q", kit.ErrInvalidDecisionResponse, a.ID)
		}

		delete(pending, a.ID)
	}

	return nil
}

func validDecisionAnswer(q kit.DecisionQuestion, a kit.DecisionAnswer) bool {
	if a.ID == "" || a.Type != q.Type || a.Refused {
		return false
	}

	if !probability(a.Probability) || (a.Confidence != nil && !probability(*a.Confidence)) {
		return false
	}

	return validChoice(q, a)
}

// Positive range checks also exclude NaN.
func probability(p float64) bool { return p >= 0 && p <= 1 }

func validChoice(q kit.DecisionQuestion, a kit.DecisionAnswer) bool {
	switch q.Type {
	case kit.DecisionBoolean:
		return len(a.Distribution) == 0
	case kit.DecisionChoice:
		if a.Choice == "" || !slices.ContainsFunc(q.Options, func(o kit.DecisionOption) bool { return o.Name == a.Choice }) {
			return false
		}
	case kit.DecisionScore:
		if !validScore(a, len(q.Levels)) {
			return false
		}
	default:
		return false
	}

	return validDistribution(q, a.Distribution)
}

func validDistribution(q kit.DecisionQuestion, distribution []kit.DecisionProbability) bool {
	// Kit may report a partial distribution, in question order.
	last := -1
	for _, d := range distribution {
		if d.Index <= last || !probability(d.Probability) {
			return false
		}

		last = d.Index

		if q.Type == kit.DecisionChoice {
			if d.Index >= len(q.Options) || q.Options[d.Index].Name != d.Name {
				return false
			}
		} else if d.Index >= len(q.Levels) || q.Levels[d.Index] != d.Name {
			return false
		}
	}

	return true
}

func validScore(a kit.DecisionAnswer, levels int) bool {
	return a.Score >= 0 && a.Score <= float64(levels-1) && a.Level >= 0 && a.Level < levels
}
