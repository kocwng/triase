package guard

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestBreakerOpensAfterThresholdAndProbesOnce(t *testing.T) {
	now := time.Unix(0, 0)
	b := NewBreaker(3, 5*time.Second)
	b.Now = func() time.Time { return now }

	for range 2 {
		if !b.Allow() {
			t.Fatal("closed breaker refused a call")
		}
		b.Done(false)
	}
	if b.State() != Closed {
		t.Fatalf("opened after 2 failures, threshold is 3")
	}
	b.Allow()
	b.Done(false)
	if b.State() != Open || !b.Blocked() || b.Allow() {
		t.Fatal("breaker should be open and refusing after 3 failures")
	}

	now = now.Add(5 * time.Second)
	if b.Blocked() {
		t.Fatal("cooldown is over, Blocked should be false")
	}
	if !b.Allow() {
		t.Fatal("first call after cooldown should be the probe")
	}
	if b.Allow() {
		t.Fatal("only one probe may run while half-open")
	}
	b.Done(false)
	if b.State() != Open {
		t.Fatal("failed probe should reopen the breaker")
	}

	now = now.Add(5 * time.Second)
	b.Allow()
	b.Done(true)
	if b.State() != Closed || b.Trips() != 2 {
		t.Fatalf("state=%s trips=%d, want closed and 2 trips", b.State(), b.Trips())
	}
}

func TestWindowUsesPriorUntilEnoughSamples(t *testing.T) {
	w := NewWindow(10, 3, 7*time.Second)
	w.Add(time.Second)
	w.Add(2 * time.Second)
	if got := w.Quantile(0.9); got != 7*time.Second {
		t.Fatalf("got %s, want the prior", got)
	}
	w.Add(3 * time.Second)
	if got := w.Quantile(0.9); got != 2*time.Second {
		t.Fatalf("p90 of 1s,2s,3s with index rounding down: got %s", got)
	}
	for range 20 {
		w.Add(10 * time.Millisecond)
	}
	if got := w.Quantile(1); got != 10*time.Millisecond {
		t.Fatalf("old samples should have rolled out, got %s", got)
	}
}

var errFlaky = errors.New("flaky")

func TestRetryStopsWhenDeadlineCannotFitAnotherCall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	calls := 0
	err := Retry(ctx, 5, time.Millisecond,
		func() time.Duration { return time.Second }, // every call "needs" 1s
		func(error) bool { return true },
		func(context.Context) error { calls++; return errFlaky })
	if !errors.Is(err, errFlaky) || calls != 1 {
		t.Fatalf("calls=%d err=%v; a retry that cannot finish before the deadline must not start", calls, err)
	}
}

func TestRetryDoesNotRetryPermanentErrors(t *testing.T) {
	calls := 0
	Retry(context.Background(), 5, time.Millisecond, func() time.Duration { return 0 },
		func(error) bool { return false },
		func(context.Context) error { calls++; return errFlaky })
	if calls != 1 {
		t.Fatalf("calls=%d, want 1", calls)
	}
}

func TestZeroPriorMeansTryTheModel(t *testing.T) {
	w := NewWindow(10, 3, 0)
	if w.Quantile(0.9) != 0 {
		t.Fatal("an empty window with no prior must not block calls")
	}
}
