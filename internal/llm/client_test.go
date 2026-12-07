package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func server(t *testing.T, answers ...string) (*httptest.Server, *atomic.Int32) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(n.Add(1)) - 1
		if answers[min(i, len(answers)-1)] == "503" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": answers[min(i, len(answers)-1)]}}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

const good = `{"category":"refund","urgency":"sedang","order_id":"wt7k2q9m4x","needs_human":false,"reply":"Halo"}`

func TestRepairRoundFixesABrokenAnswer(t *testing.T) {
	srv, calls := server(t, "Berikut hasilnya: {category: refund", good)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRepairs: 1}
	res, meta, err := c.Triage(context.Background(), "mau refund order WT-7K2Q9M4X")
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || !meta.Repaired || meta.FirstError == "" {
		t.Fatalf("calls=%d meta=%+v", calls.Load(), meta)
	}
	if *res.OrderID != "WT-7K2Q9M4X" {
		t.Fatalf("order id not canonical: %s", *res.OrderID)
	}
}

func TestGivesUpAfterRepairsAsBadOutput(t *testing.T) {
	srv, _ := server(t, `{"category":"complaint","urgency":"sedang","order_id":null,"needs_human":false,"reply":"x"}`)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRepairs: 1}
	_, meta, err := c.Triage(context.Background(), "halo")
	if !errors.Is(err, ErrBadOutput) || meta.Calls != 2 {
		t.Fatalf("err=%v calls=%d", err, meta.Calls)
	}
}

func Test5xxIsUnavailable(t *testing.T) {
	srv, _ := server(t, "503")
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	if _, _, err := c.Triage(context.Background(), "halo"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err=%v", err)
	}
}

func TestParseFencedAndRejectsExtraFields(t *testing.T) {
	if _, err := Parse("```json\n" + good + "\n```"); err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(`{"category":"refund","urgency":"sedang","order_id":null,"needs_human":false,"reply":"x","refund_amount":"100%"}`); err == nil {
		t.Fatal("unknown fields must be rejected")
	}
}
