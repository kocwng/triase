/*
Package pipeline decides when a message goes to the model, when it goes to
the rules engine, and when it gets nothing. There are four strategies, from
the one most people write first to the one I ended up with:

	direct   one goroutine per message, straight to the LLM, 3 tries.
	queue    bounded FIFO queue, fixed workers, 503 when the queue is full.
	degrade  queue + circuit breaker + deadline check; anything that cannot
	         get the LLM in time gets the rules result instead.
	twopass  rules result immediately for everyone, then the LLM upgrades
	         tickets in priority order while there is time before the SLA.
*/
package pipeline

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"triase/internal/guard"
	"triase/internal/llm"
	"triase/internal/triage"
)

type Strategy string

const (
	Direct  Strategy = "direct"
	Queue   Strategy = "queue"
	Degrade Strategy = "degrade"
	TwoPass Strategy = "twopass"
)

func ParseStrategy(s string) (Strategy, error) {
	switch Strategy(s) {
	case Direct, Queue, Degrade, TwoPass:
		return Strategy(s), nil
	}
	return "", fmt.Errorf("unknown strategy %q (direct, queue, degrade, twopass)", s)
}

type Triager interface {
	Triage(ctx context.Context, text string) (triage.Result, llm.Meta, error)
}

type Config struct {
	Strategy    Strategy
	Workers     int           // concurrent LLM calls (not used by direct)
	QueueSize   int           // queue, degrade, twopass
	SLA         time.Duration // a triage that shows up after this is too late
	CallTimeout time.Duration // per LLM call
	Retries     int           // extra attempts after the first

	BreakerThreshold int
	BreakerCooldown  time.Duration
	LatencyPrior     time.Duration // used until the window has enough samples

	// Finalize post-processes every model answer (rules.Merge in main).
	Finalize func(text string, r triage.Result) triage.Result
}

var ErrQueueFull = errors.New("queue full")

type Counters struct {
	Submitted  atomic.Int64
	Rejected   atomic.Int64
	LLMOK      atomic.Int64
	LLMFail    atomic.Int64
	LLMCalls   atomic.Int64
	ToRules    atomic.Int64
	Overflow   atomic.Int64
	Expired    atomic.Int64
	BreakerRej atomic.Int64
	InFlight   atomic.Int64
}

type Service struct {
	cfg     Config
	llm     Triager
	rules   func(string) triage.Result
	Store   *Store
	Breaker *guard.Breaker
	Window  *guard.Window
	C       Counters

	fifo chan *Ticket
	pq   *prioQueue

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func New(cfg Config, llmc Triager, rules func(string) triage.Result) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		cfg:     cfg,
		llm:     llmc,
		rules:   rules,
		Store:   NewStore(),
		Breaker: guard.NewBreaker(cfg.BreakerThreshold, cfg.BreakerCooldown),
		Window:  guard.NewWindow(200, 20, cfg.LatencyPrior),
		ctx:     ctx,
		cancel:  cancel,
	}
	switch cfg.Strategy {
	case Queue, Degrade:
		s.fifo = make(chan *Ticket, cfg.QueueSize)
		for range cfg.Workers {
			s.wg.Go(s.fifoWorker)
		}
	case TwoPass:
		s.pq = newPrioQueue(cfg.QueueSize)
		for range cfg.Workers {
			s.wg.Go(s.prioWorker)
		}
	}
	return s
}

func (s *Service) Config() Config { return s.cfg }

func (s *Service) Close() {
	s.cancel()
	if s.pq != nil {
		s.pq.close()
	}
	s.wg.Wait()
}

func (s *Service) QueueLen() int {
	switch {
	case s.fifo != nil:
		return len(s.fifo)
	case s.pq != nil:
		return s.pq.len()
	}
	return 0
}

// Submit registers a message and hands it to the strategy. It never blocks
// on the model.
func (s *Service) Submit(text string) (*Ticket, error) {
	t := s.Store.New(text, s.cfg.SLA)
	s.C.Submitted.Add(1)
	switch s.cfg.Strategy {
	case Direct:
		s.wg.Go(func() { s.direct(t) })
	case Queue:
		select {
		case s.fifo <- t:
		default:
			s.C.Rejected.Add(1)
			t.finish(Rejected, "queue full")
			return t, ErrQueueFull
		}
	case Degrade:
		select {
		case s.fifo <- t:
		default:
			s.C.Overflow.Add(1)
			s.useRules(t, "overflow")
		}
	case TwoPass:
		r := s.rules(text)
		t.addVersion(Version{Source: FromRules, Reason: "first pass", Result: r})
		t.prio = priority(r)
		if !s.pq.push(t) {
			s.C.Overflow.Add(1)
			s.C.ToRules.Add(1)
			t.finish(Done, "")
		}
	}
	return t, nil
}

/*
direct is the version that looks fine in a demo: call the model, retry on
error, give up after three tries. Nothing limits how many calls are open at
once, so during a flood every message is waiting on a model that is busy
with every other message.
*/
func (s *Service) direct(t *Ticket) {
	s.C.InFlight.Add(1)
	defer s.C.InFlight.Add(-1)
	var lastErr error
	for range 1 + s.cfg.Retries {
		ctx, cancel := context.WithTimeout(s.ctx, s.cfg.CallTimeout)
		res, meta, err := s.llm.Triage(ctx, t.Text)
		cancel()
		res = s.finalize(t.Text, res, err)
		s.countCall(t, meta, err)
		if err == nil {
			t.addVersion(Version{Source: FromLLM, Result: res})
			t.finish(Done, "")
			return
		}
		lastErr = err
	}
	t.finish(Failed, lastErr.Error())
}

func (s *Service) fifoWorker() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case t := <-s.fifo:
			if s.cfg.Strategy == Queue {
				s.queued(t)
			} else {
				s.degrade(t)
			}
		}
	}
}

// queued is the classic worker: bounded concurrency, timeouts, retries,
// but it does not know or care that the message is already too old.
func (s *Service) queued(t *Ticket) {
	s.C.InFlight.Add(1)
	defer s.C.InFlight.Add(-1)
	var res triage.Result
	err := guard.Retry(s.ctx, 1+s.cfg.Retries, 200*time.Millisecond, func() time.Duration { return 0 }, isUnavailable,
		func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
			defer cancel()
			r, meta, err := s.llm.Triage(ctx, t.Text)
			s.countCall(t, meta, err)
			res = s.finalize(t.Text, r, err)
			return err
		})
	if err != nil {
		t.finish(Failed, err.Error())
		return
	}
	t.addVersion(Version{Source: FromLLM, Result: res})
	t.finish(Done, "")
}

func (s *Service) degrade(t *Ticket) {
	if why := s.skipReason(t); why != "" {
		s.useRules(t, why)
		return
	}
	if res, ok := s.callGuarded(t); ok {
		t.addVersion(Version{Source: FromLLM, Result: res})
		t.finish(Done, "")
		return
	}
	s.useRules(t, "llm error")
}

func (s *Service) prioWorker() {
	for {
		t, ok := s.pq.pop()
		if !ok {
			return
		}
		if why := s.skipReason(t); why != "" {
			if why == "breaker open" {
				// The rules version is already there. Put the ticket back
				// and wait for the cooldown instead of draining the queue.
				if !s.pq.push(t) {
					s.C.ToRules.Add(1)
					t.finish(Done, "")
				}
				select {
				case <-s.ctx.Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
				continue
			}
			s.C.ToRules.Add(1)
			t.finish(Done, "")
			continue
		}
		if res, ok := s.callGuarded(t); ok {
			t.addVersion(Version{Source: FromLLM, Result: res})
		} else {
			s.C.ToRules.Add(1)
		}
		t.finish(Done, "")
	}
}

// skipReason says why a ticket should not go to the model right now.
func (s *Service) skipReason(t *Ticket) string {
	need := s.Window.Quantile(0.9)
	if time.Until(t.Deadline) < need {
		s.C.Expired.Add(1)
		return "deadline"
	}
	if s.Breaker.Blocked() {
		s.C.BreakerRej.Add(1)
		return "breaker open"
	}
	return ""
}

func (s *Service) callGuarded(t *Ticket) (triage.Result, bool) {
	s.C.InFlight.Add(1)
	defer s.C.InFlight.Add(-1)
	deadline := t.Deadline
	if d := time.Now().Add(s.cfg.CallTimeout); d.Before(deadline) {
		deadline = d
	}
	ctx, cancel := context.WithDeadline(s.ctx, deadline)
	defer cancel()
	var res triage.Result
	err := guard.Retry(ctx, 1+s.cfg.Retries, 200*time.Millisecond,
		func() time.Duration { return s.Window.Quantile(0.9) }, isUnavailable,
		func(ctx context.Context) error {
			if !s.Breaker.Allow() {
				s.C.BreakerRej.Add(1)
				return errBreaker
			}
			r, meta, err := s.llm.Triage(ctx, t.Text)
			s.countCall(t, meta, err)
			s.Breaker.Done(!errors.Is(err, llm.ErrUnavailable))
			if err == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				s.Window.Add(meta.Latency)
			}
			res = s.finalize(t.Text, r, err)
			return err
		})
	return res, err == nil
}

var errBreaker = errors.New("breaker open")

func (s *Service) finalize(text string, r triage.Result, err error) triage.Result {
	if err != nil || s.cfg.Finalize == nil {
		return r
	}
	return s.cfg.Finalize(text, r)
}

func isUnavailable(err error) bool { return errors.Is(err, llm.ErrUnavailable) }

func (s *Service) countCall(t *Ticket, meta llm.Meta, err error) {
	s.C.LLMCalls.Add(int64(meta.Calls))
	t.addCalls(meta.Calls)
	if err == nil {
		s.C.LLMOK.Add(1)
	} else {
		s.C.LLMFail.Add(1)
	}
}

func (s *Service) useRules(t *Ticket, why string) {
	s.C.ToRules.Add(1)
	t.addVersion(Version{Source: FromRules, Reason: why, Result: s.rules(t.Text)})
	t.finish(Done, "")
}

/*
priority comes from the rules pass. It is a cheap guess, but it is enough
to make sure "uang kepotong dua kali, konsernya nanti malam" reaches the
model before "jam berapa gate dibuka?".
*/
func priority(r triage.Result) int {
	p := 0
	switch r.Urgency {
	case triage.Tinggi:
		p += 2
	case triage.Sedang:
		p++
	}
	if r.NeedsHuman {
		p++
	}
	return p
}

type prioQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  ticketHeap
	max    int
	closed bool
}

func newPrioQueue(max int) *prioQueue {
	q := &prioQueue{max: max}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *prioQueue) push(t *Ticket) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || len(q.items) >= q.max {
		return false
	}
	heap.Push(&q.items, t)
	q.cond.Signal()
	return true
}

func (q *prioQueue) pop() (*Ticket, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.closed {
		q.cond.Wait()
	}
	if q.closed {
		return nil, false
	}
	return heap.Pop(&q.items).(*Ticket), true
}

func (q *prioQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

func (q *prioQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

// ticketHeap orders by priority, then oldest first.
type ticketHeap []*Ticket

func (h ticketHeap) Len() int { return len(h) }
func (h ticketHeap) Less(i, j int) bool {
	if h[i].prio != h[j].prio {
		return h[i].prio > h[j].prio
	}
	return h[i].seq < h[j].seq
}
func (h ticketHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *ticketHeap) Push(x any)   { *h = append(*h, x.(*Ticket)) }
func (h *ticketHeap) Pop() any {
	old := *h
	n := len(old)
	t := old[n-1]
	*h = old[:n-1]
	return t
}
