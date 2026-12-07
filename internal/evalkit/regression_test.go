package evalkit

import (
	"encoding/json"
	"os"
	"testing"

	"triase/internal/cassette"
	"triase/internal/llm"
	"triase/internal/rules"
	"triase/internal/triage"
)

/*
These tests run in CI without a model. They replay the recorded Gemma
answers through the same parse, ground and validate code the service uses,
and run the rules engine on the held-out test set. If either score drops
below data/baseline.json, something in the code made triage worse.

If the system prompt changes, the cassette no longer describes the current
prompt and the test fails until it is re-recorded with `make eval-llm`.
*/

type baseline struct {
	Gemma map[string]float64 `json:"gemma_replay_test"`
	Rules map[string]float64 `json:"rules_test"`
}

const tolerance = 0.005

func loadBaseline(t *testing.T) baseline {
	b, err := os.ReadFile("../../data/baseline.json")
	if err != nil {
		t.Skip("no data/baseline.json yet")
	}
	var bl baseline
	if err := json.Unmarshal(b, &bl); err != nil {
		t.Fatal(err)
	}
	return bl
}

func check(t *testing.T, name string, got Report, want map[string]float64) {
	t.Helper()
	have := map[string]float64{
		"category_acc": got.Category, "urgency_acc": got.Urgency, "order_id_acc": got.OrderID,
		"needs_human_acc": got.NeedsHuman, "urgent_recall": got.UrgentRecall,
	}
	for k, w := range want {
		if have[k] < w-tolerance {
			t.Errorf("%s %s dropped: %.3f, baseline %.3f", name, k, have[k], w)
		}
	}
}

// Replay is what the LLM client does with a recorded answer.
func Replay(e cassette.Entry, text string) *triage.Result {
	for _, raw := range e.Responses {
		r, err := llm.Parse(raw)
		if err != nil {
			continue
		}
		triage.Ground(&r, text)
		if triage.Validate(r) == nil {
			return &r
		}
	}
	return nil
}

func TestGemmaReplayDoesNotRegress(t *testing.T) {
	bl := loadBaseline(t)
	entries, err := cassette.Load("../../data/cassette.jsonl")
	if err != nil {
		t.Skip("no cassette recorded yet")
	}
	for _, e := range entries {
		if e.PromptVersion != triage.PromptVersion() {
			t.Fatalf("cassette was recorded with prompt %s but the prompt is now %s; run `make eval-llm`",
				e.PromptVersion, triage.PromptVersion())
		}
	}
	items, err := Load("../../data/test.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var preds []Pred
	for _, it := range items {
		e, ok := entries[cassette.Key(it.Text)]
		if !ok {
			t.Fatalf("%s is not in the cassette", it.ID)
		}
		r := Replay(e, it.Text)
		if r != nil {
			m := rules.Merge(it.Text, *r)
			r = &m
		}
		preds = append(preds, Pred{ID: it.ID, Result: r})
	}
	check(t, "gemma replay", Score(items, preds), bl.Gemma)
}

func TestRulesDoNotRegress(t *testing.T) {
	bl := loadBaseline(t)
	items, err := Load("../../data/test.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var preds []Pred
	for _, it := range items {
		r := rules.Triage(it.Text)
		preds = append(preds, Pred{ID: it.ID, Result: &r})
	}
	check(t, "rules", Score(items, preds), bl.Rules)
}
