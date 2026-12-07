/*
Package guard has the small pieces that keep a slow or dead model from
taking the whole service down with it: a circuit breaker, a rolling latency
window used to decide whether a call can still finish before its deadline,
and a retry helper that refuses to retry past that deadline.
*/
package guard

import (
	"context"
	"math/rand/v2"
	"slices"
	"sync"
	"time"
)

type State int

const (
	Closed State = iota
	Open
	HalfOpen
)

func (s State) String() string {
	return [...]string{"closed", "open", "half-open"}[s]
}

/*
Breaker opens after Threshold consecutive failures. While open it rejects
calls for Cooldown, then lets exactly one probe through (half-open). A
successful probe closes it, a failed one opens it again.
*/
type Breaker struct {
	Threshold int
	Cooldown  time.Duration
	Now       func() time.Time

	mu       sync.Mutex
	state    State
	fails    int
	openedAt time.Time
	probing  bool
	trips    int
}

func NewBreaker(threshold int, cooldown time.Duration) *Breaker {
	return &Breaker{Threshold: threshold, Cooldown: cooldown, Now: time.Now}
}

// Allow reports whether a call may go to the model right now. If it returns
// true, the caller must report the outcome with Done.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Closed:
		return true
	case Open:
		if b.Now().Sub(b.openedAt) < b.Cooldown {
			return false
		}
		b.state = HalfOpen
		b.probing = true
		return true
	default:
		if b.probing {
			return false
		}
		b.probing = true
		return true
	}
}

func (b *Breaker) Done(ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ok {
		b.fails = 0
		b.state = Closed
		b.probing = false
		return
	}
	b.fails++
	if b.state == HalfOpen || b.fails >= b.Threshold {
		if b.state != Open {
			b.trips++
		}
		b.state = Open
		b.openedAt = b.Now()
		b.probing = false
	}
}

// Blocked reports whether Allow would refuse right now, without taking the
// half-open probe slot.
func (b *Breaker) Blocked() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Open:
		return b.Now().Sub(b.openedAt) < b.Cooldown
	case HalfOpen:
		return b.probing
	}
	return false
}

func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

func (b *Breaker) Trips() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.trips
}

/*
Window keeps the last N call latencies. Quantile(0.9) is the number the
router uses to ask "if I start this call now, will it finish before the
message's deadline?". Calls that time out are recorded too, with the time
they had used, so a model that suddenly slows down pushes p90 up instead of
disappearing from the window.

Until it has seen Min samples it returns Prior. A Prior of zero means "no
opinion yet, try the model". An earlier version used a fixed 6 s prior; with
a 5 s SLA it skipped every call, never collected a sample, and stayed on the
rules engine forever.
*/
type Window struct {
	N     int
	Min   int
	Prior time.Duration

	mu   sync.Mutex
	buf  []time.Duration
	next int
}

func NewWindow(n, min int, prior time.Duration) *Window {
	return &Window{N: n, Min: min, Prior: prior}
}

func (w *Window) Add(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) < w.N {
		w.buf = append(w.buf, d)
		return
	}
	w.buf[w.next] = d
	w.next = (w.next + 1) % w.N
}

func (w *Window) Quantile(q float64) time.Duration {
	w.mu.Lock()
	if len(w.buf) < w.Min {
		w.mu.Unlock()
		return w.Prior
	}
	s := slices.Clone(w.buf)
	w.mu.Unlock()
	slices.Sort(s)
	i := int(q * float64(len(s)-1))
	return s[i]
}

/*
Retry runs fn up to attempts times with full-jitter exponential backoff. It
only retries errors for which retryable returns true, and it gives up early
when the context deadline is closer than need, because starting a call that
cannot finish only adds load to a model that is already struggling.
*/
func Retry(ctx context.Context, attempts int, base time.Duration, need func() time.Duration, retryable func(error) bool, fn func(context.Context) error) error {
	var err error
	for i := range attempts {
		if i > 0 {
			backoff := time.Duration(rand.Int64N(int64(base) << (i - 1)))
			if !fits(ctx, backoff+need()) {
				return err
			}
			t := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				t.Stop()
				return err
			case <-t.C:
			}
		}
		err = fn(ctx)
		if err == nil || !retryable(err) {
			return err
		}
	}
	return err
}

func fits(ctx context.Context, need time.Duration) bool {
	dl, ok := ctx.Deadline()
	if !ok {
		return true
	}
	return time.Until(dl) > need
}
