package pipeline

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"triase/internal/llm"
	"triase/internal/triage"
)

// fakeModel answers after delay, or fails while down is set.
type fakeModel struct {
	delay time.Duration
	down  atomic.Bool
	calls atomic.Int32
}

func (f *fakeModel) Triage(ctx context.Context, text string) (triage.Result, llm.Meta, error) {
	f.calls.Add(1)
	if f.down.Load() {
		return triage.Result{}, llm.Meta{Calls: 1}, llm.ErrUnavailable
	}
	select {
	case <-time.After(f.delay):
	case <-ctx.Done():
		return triage.Result{}, llm.Meta{Calls: 1}, errors.Join(llm.ErrUnavailable, ctx.Err())
	}
	return triage.Result{Category: triage.Refund, Urgency: triage.Sedang, Reply: "llm"}, llm.Meta{Calls: 1, Latency: f.delay}, nil
}

func rulesStub(text string) triage.Result {
	u := triage.Rendah
	if text == "urgent" {
		u = triage.Tinggi
	}
	return triage.Result{Category: triage.Lainnya, Urgency: u, Reply: "rules"}
}

func cfg(s Strategy) Config {
	return Config{Strategy: s, Workers: 1, QueueSize: 2, SLA: time.Second, CallTimeout: time.Second,
		Retries: 1, BreakerThreshold: 2, BreakerCooldown: time.Hour, LatencyPrior: 50 * time.Millisecond}
}

func waitDone(t *testing.T, tk *Ticket) TicketView {
	t.Helper()
	for range 200 {
		if v := tk.View(); v.Status != Pending {
			return v
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("ticket %s still pending", tk.ID)
	return TicketView{}
}

func TestTwoPassAnswersWithRulesImmediatelyThenUpgrades(t *testing.T) {
	s := New(cfg(TwoPass), &fakeModel{delay: 30 * time.Millisecond}, rulesStub)
	defer s.Close()
	tk, _ := s.Submit("halo")
	if v := tk.View(); v.Latest == nil || v.Latest.Source != FromRules {
		t.Fatal("twopass must have a rules result the moment Submit returns")
	}
	v := waitDone(t, tk)
	if len(v.Versions) != 2 || v.Latest.Source != FromLLM {
		t.Fatalf("want rules then llm, got %+v", v.Versions)
	}
}

func TestTwoPassServesUrgentFirst(t *testing.T) {
	m := &fakeModel{delay: 40 * time.Millisecond}
	c := cfg(TwoPass)
	c.QueueSize = 10
	s := New(c, m, rulesStub)
	defer s.Close()
	first, _ := s.Submit("blocker") // occupies the only worker
	time.Sleep(5 * time.Millisecond)
	low, _ := s.Submit("biasa")
	high, _ := s.Submit("urgent")
	waitDone(t, first)
	hv, lv := waitDone(t, high), waitDone(t, low)
	if hv.Latest.At >= lv.Latest.At {
		t.Fatalf("urgent message (%s) was upgraded after the low one (%s)", hv.Latest.At, lv.Latest.At)
	}
}

func TestQueueRejectsWhenFull(t *testing.T) {
	s := New(cfg(Queue), &fakeModel{delay: 200 * time.Millisecond}, rulesStub)
	defer s.Close()
	var rejected int
	for range 5 {
		if _, err := s.Submit("x"); errors.Is(err, ErrQueueFull) {
			rejected++
		}
	}
	// 1 in the worker + 2 in the queue fit; the other 2 are turned away.
	if rejected < 2 {
		t.Fatalf("rejected=%d, want at least 2", rejected)
	}
}

func TestDegradeFallsBackToRulesOnOverflowAndBreaker(t *testing.T) {
	m := &fakeModel{delay: 100 * time.Millisecond}
	s := New(cfg(Degrade), m, rulesStub)
	defer s.Close()
	var tickets []*Ticket
	for range 5 {
		tk, err := s.Submit("x")
		if err != nil {
			t.Fatal("degrade must never reject")
		}
		tickets = append(tickets, tk)
	}
	overflow := 0
	for _, tk := range tickets {
		v := waitDone(t, tk)
		if v.Latest == nil {
			t.Fatal("every degrade ticket must end with a result")
		}
		if v.Latest.Reason == "overflow" {
			overflow++
		}
	}
	if overflow == 0 {
		t.Fatal("expected overflow to go to rules")
	}

	m.down.Store(true)
	for range 3 {
		waitDone(t, mustSubmit(t, s))
	}
	if s.Breaker.State().String() != "open" {
		t.Fatalf("breaker should be open after the model went down, is %s", s.Breaker.State())
	}
	before := m.calls.Load()
	v := waitDone(t, mustSubmit(t, s))
	if m.calls.Load() != before || v.Latest.Source != FromRules || v.Latest.Reason != "breaker open" {
		t.Fatalf("open breaker must skip the model: calls %d→%d, %+v", before, m.calls.Load(), v.Latest)
	}
}

func TestDirectRetriesThenFails(t *testing.T) {
	m := &fakeModel{}
	m.down.Store(true)
	s := New(cfg(Direct), m, rulesStub)
	defer s.Close()
	v := waitDone(t, mustSubmit(t, s))
	if v.Status != Failed || v.LLMCalls != 2 || v.Latest != nil {
		t.Fatalf("direct with 1 retry should make 2 calls and fail with nothing: %+v", v)
	}
}

func mustSubmit(t *testing.T, s *Service) *Ticket {
	t.Helper()
	tk, err := s.Submit("x")
	if err != nil {
		t.Fatal(err)
	}
	return tk
}
