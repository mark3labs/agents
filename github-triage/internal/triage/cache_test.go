package triage

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mark3labs/bonnie"
	kit "github.com/mark3labs/kit/pkg/kit"
)

func openCacheStore(t *testing.T, path string) *Store {
	t.Helper()

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		err := db.Close()
		if err != nil {
			t.Errorf("close cache: %v", err)
		}
	})

	_, err = db.ExecContext(t.Context(), schema)
	if err != nil {
		t.Fatal(err)
	}

	var st Store

	st.db = db

	return &st
}

const cacheFix = "fix"

func cacheFixture() (bonnie.DecisionRequest, *kit.DecisionResult) {
	var req bonnie.DecisionRequest

	req.Key = "run-1"
	req.State.Text = "diff"
	req.ProviderOptions = map[string]any{"a": 1, "b": 2}
	req.Questions = []kit.DecisionQuestion{
		kit.BooleanQuestion("safe", "Safe?"),
		kit.ChoiceQuestion(GroupType, "Type?", cacheOption(cacheFix), cacheOption(fixtureDocs)),
		kit.ScoreQuestion("risk", "Risk?", "low", "high"),
	}

	var result kit.DecisionResult

	result.Model = "resolved"
	result.Usage.InputTokens = 123
	result.Answers = cacheAnswers(math.Nextafter(0.95, 0))

	return req, &result
}

func cacheOption(name string) kit.DecisionOption {
	var option kit.DecisionOption

	option.Name = name

	return option
}

func cacheAnswers(p float64) []kit.DecisionAnswer {
	var safe, choice, risk kit.DecisionAnswer

	safe.ID, safe.Type = "safe", kit.DecisionBoolean
	safe.Probability = p

	choice.ID, choice.Type = GroupType, kit.DecisionChoice
	choice.Choice = cacheFix
	choice.Confidence = &p
	choice.Distribution = []kit.DecisionProbability{
		{Index: 0, Name: cacheFix, Probability: p},
		{Index: 1, Name: fixtureDocs, Probability: 1 - p},
	}

	risk.ID, risk.Type = "risk", kit.DecisionScore
	risk.Score = 1 - p

	return []kit.DecisionAnswer{safe, choice, risk}
}

func TestCachedDecideReplay(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	st := openCacheStore(t, path)
	req, want := cacheFixture()
	calls := 0
	decide := st.CachedDecide("model", func(_ context.Context, in bonnie.DecisionRequest) (*kit.DecisionResult, error) {
		calls++

		if !reflect.DeepEqual(in, req) {
			t.Fatalf("request changed: %+v", in)
		}

		_, res := cacheFixture()

		return res, nil
	})

	for _, key := range []string{"first", "second"} {
		req.Key = key

		got, err := decide(t.Context(), req)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, %v", got, err)
		}

		got.Answers[0].Probability = 1
	}

	if calls != 1 {
		t.Fatalf("called model %d times", calls)
	}

	err := st.db.Close()
	if err != nil {
		t.Fatal(err)
	}

	st = openCacheStore(t, path)
	req.Model = "model"
	req.ProviderOptions = map[string]any{"b": 2, "a": 1}

	got, err := st.CachedDecide("other", nil)(t.Context(), req)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("replay got %+v, %v", got, err)
	}

	assertChangedRequestsMiss(t, st)
}

func assertChangedRequestsMiss(t *testing.T, st *Store) {
	t.Helper()

	for name, change := range map[string]func(*bonnie.DecisionRequest){
		"state":    func(r *bonnie.DecisionRequest) { r.State.Text += "!" },
		"question": func(r *bonnie.DecisionRequest) { r.Questions[0].Instructions += "!" },
		"option":   func(r *bonnie.DecisionRequest) { r.Questions[1].Options[0].Description = "bug" },
		"provider": func(r *bonnie.DecisionRequest) { r.ProviderOptions["a"] = 2 },
		"model":    func(r *bonnie.DecisionRequest) { r.Model = "other" },
	} {
		r, _ := cacheFixture()
		change(&r)

		_, err := st.CachedDecide("model", nil)(t.Context(), r)
		if err == nil {
			t.Errorf("replayed changed %s", name)
		}
	}
}

func TestCachedDecideRejectsInvalid(t *testing.T) {
	t.Parallel()
	st := openCacheStore(t, ":memory:")
	req, good := cacheFixture()
	failure := context.DeadlineExceeded

	var (
		result *kit.DecisionResult
		err    error
	)

	decide := st.CachedDecide("model", func(context.Context, bonnie.DecisionRequest) (*kit.DecisionResult, error) {
		return result, err
	})
	result, err = good, failure

	_, got := decide(t.Context(), req)
	if !errors.Is(got, failure) {
		t.Fatalf("provider error: %v", got)
	}

	result, err = nil, nil

	_, got = decide(t.Context(), req)
	if got == nil {
		t.Fatal("accepted nil")
	}

	for name, change := range invalidAnswers() {
		_, result = cacheFixture()
		change(result)

		_, got := decide(t.Context(), req)
		if got == nil {
			t.Errorf("accepted %s", name)
		}
	}

	var count int

	e := st.db.QueryRowContext(t.Context(), "SELECT count(*) FROM decision_cache").Scan(&count)
	if e != nil || count != 0 {
		t.Fatalf("cached %d invalid results: %v", count, e)
	}

	result = good

	_, e = decide(t.Context(), req)
	if e != nil {
		t.Fatal(e)
	}

	assertCacheRepair(t, st, req, decide, good)
}

func assertCacheRepair(
	t *testing.T, st *Store, req bonnie.DecisionRequest, decide DecideFunc, good *kit.DecisionResult,
) {
	t.Helper()

	for _, raw := range []string{"{", `{"answers":[]}`} {
		_, e := st.db.ExecContext(t.Context(), "UPDATE decision_cache SET result=?", raw)
		if e != nil {
			t.Fatal(e)
		}

		replay := st.CachedDecide("model", nil)

		_, e = replay(t.Context(), req)
		if e == nil {
			t.Fatal("replayed corrupt entry")
		}

		_, e = decide(t.Context(), req)
		if e != nil {
			t.Fatal(e)
		}

		got, e := replay(t.Context(), req)
		if e != nil || !reflect.DeepEqual(got, good) {
			t.Fatalf("repair: %+v, %v", got, e)
		}
	}
}

func invalidAnswers() map[string]func(*kit.DecisionResult) {
	return map[string]func(*kit.DecisionResult){
		"missing":      func(r *kit.DecisionResult) { r.Answers = r.Answers[:2] },
		"duplicate":    func(r *kit.DecisionResult) { r.Answers[1] = r.Answers[0] },
		"unknown":      func(r *kit.DecisionResult) { r.Answers[0].ID = "other" },
		"wrong type":   func(r *kit.DecisionResult) { r.Answers[0].Type = kit.DecisionScore },
		"refused":      func(r *kit.DecisionResult) { r.Answers[0].Refused = true },
		"nan":          func(r *kit.DecisionResult) { r.Answers[0].Probability = math.NaN() },
		"probability":  func(r *kit.DecisionResult) { r.Answers[0].Probability = 1.1 },
		"choice":       func(r *kit.DecisionResult) { r.Answers[1].Choice = "unknown" },
		"distribution": func(r *kit.DecisionResult) { r.Answers[1].Distribution[0].Probability = -0.1 },
		"score":        func(r *kit.DecisionResult) { r.Answers[2].Score = 2 },
	}
}
