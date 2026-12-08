package pipeline

import (
	"context"
	"errors"
	"strconv"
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

// blockingModel menahan setiap call sampai context-nya dibatalkan.
type blockingModel struct{ started chan struct{} }

func (b blockingModel) Triage(ctx context.Context, _ string) (triage.Result, llm.Meta, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return triage.Result{}, llm.Meta{Calls: 1}, errors.Join(llm.ErrUnavailable, ctx.Err())
}

func TestShutdownLeavesUnfinishedWorkPending(t *testing.T) {
	for _, st := range []Strategy{TwoPass, Degrade, Queue} {
		t.Run(string(st), func(t *testing.T) {
			m := blockingModel{started: make(chan struct{}, 1)}
			c := cfg(st)
			c.QueueSize = 5
			c.SLA = time.Minute
			c.CallTimeout = time.Minute
			s := New(c, m, rulesStub)
			inflight := mustSubmit(t, s)
			<-m.started
			queued := mustSubmit(t, s)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			if err := s.Shutdown(ctx); err == nil {
				t.Fatal("a call that never returns must hit the drain timeout")
			}
			for _, tk := range []*Ticket{inflight, queued} {
				if v := tk.View(); v.Status != Pending {
					t.Fatalf("%s ended as %s during shutdown, want pending", tk.ID, v.Status)
				}
			}
			if a := s.C.AnsweredRules.Load() + s.C.AnsweredLLM.Load() + s.C.AnsweredNone.Load(); a != 0 {
				t.Fatalf("shutdown must not count tickets as answered, got %d", a)
			}
		})
	}
}

func TestRecoverRequeuesPendingFromStore(t *testing.T) {
	st := NewMemStore()
	c := cfg(TwoPass)
	c.Store = st
	c.QueueSize = 5
	c.SLA = time.Minute
	m := blockingModel{started: make(chan struct{}, 1)}
	s := New(c, m, rulesStub)
	a, _ := s.Submit("a")
	b, _ := s.Submit("b")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	s.Shutdown(ctx)
	cancel()

	s2 := New(c, &fakeModel{delay: time.Millisecond}, rulesStub)
	defer s2.Close()
	if n, err := s2.Recover(); n != 2 || err != nil {
		t.Fatalf("recover: %d %v", n, err)
	}
	for _, tk := range []*Ticket{a, b} {
		v := waitDone(t, tk)
		if len(v.Versions) != 2 || v.Versions[0].Source != FromRules || v.Latest.Source != FromLLM {
			t.Fatalf("%s: recovered ticket must keep its rules version and get one LLM version: %+v", tk.ID, v.Versions)
		}
	}
	if s2.C.AnsweredLLM.Load() != 2 || s2.C.Recovered.Load() != 2 {
		t.Fatalf("answered_llm=%d recovered=%d", s2.C.AnsweredLLM.Load(), s2.C.Recovered.Load())
	}
}

func TestIngestIsIdempotentAndRetriesRejected(t *testing.T) {
	s := New(cfg(Queue), &fakeModel{delay: 100 * time.Millisecond}, rulesStub)
	defer s.Close()
	a, created, _ := s.Ingest("p", "1", "x")
	b, created2, _ := s.Ingest("p", "1", "x")
	if !created || created2 || a != b {
		t.Fatal("same provider+id must return the same ticket")
	}
	// Kirim terus sampai queue penuh dan satu pesan ditolak.
	var r *Ticket
	var id string
	for i := 2; i < 10 && r == nil; i++ {
		id = strconv.Itoa(i)
		if tk, _, err := s.Ingest("p", id, "x"); errors.Is(err, ErrQueueFull) {
			r = tk
		}
	}
	if r == nil || r.View().Status != Rejected {
		t.Fatal("want a rejection once the queue is full")
	}
	waitDone(t, a)
	time.Sleep(400 * time.Millisecond)
	// Helpdesk mengirim ulang setelah 503: ticket yang sama dicoba lagi, bukan ditolak selamanya.
	r2, _, err := s.Ingest("p", id, "x")
	if err != nil || r2.ID != r.ID {
		t.Fatalf("redelivery after rejection: %v id %s vs %s", err, r2.ID, r.ID)
	}
	if v := waitDone(t, r2); v.Status != Done {
		t.Fatalf("redelivered ticket ended %s", v.Status)
	}
}

func TestMemStorePurge(t *testing.T) {
	st := NewMemStore()
	old := newTicket("p", "old", "x", time.Second)
	old.Received = time.Now().Add(-48 * time.Hour)
	st.Create(old)
	st.Create(newTicket("p", "new", "y", time.Second))
	if n, _ := st.Purge(time.Now().Add(-24 * time.Hour)); n != 1 {
		t.Fatalf("purged %d", n)
	}
	if _, err := st.GetByExt("p", "old"); !errors.Is(err, ErrNotFound) {
		t.Fatal("purged ticket still reachable by ext id")
	}
	if _, err := st.Get("m-2"); err != nil {
		t.Fatal("recent ticket must stay")
	}
}
