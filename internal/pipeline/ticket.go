package pipeline

import (
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"triase/internal/triage"
)

type Source string

const (
	FromLLM   Source = "llm"
	FromRules Source = "rules"
)

// Version is one triage result a CS agent could have seen, and when it
// became visible. In twopass a ticket gets a rules version first and an LLM
// version later; everywhere else it gets at most one.
type Version struct {
	Source Source        `json:"source"`
	At     time.Duration `json:"at_ns"`
	Reason string        `json:"reason,omitempty"`
	Result triage.Result `json:"result"`
}

type Status string

const (
	Pending  Status = "pending"
	Done     Status = "done"
	Rejected Status = "rejected"
	Failed   Status = "failed"
)

type Ticket struct {
	ID       string
	Text     string
	Received time.Time
	Deadline time.Time

	// prio is set once at submit time from the rules pass (twopass only).
	prio int
	seq  uint64

	mu       sync.Mutex
	status   Status
	versions []Version
	llmCalls int
	errMsg   string
}

func (t *Ticket) addVersion(v Version) {
	t.mu.Lock()
	defer t.mu.Unlock()
	v.At = time.Since(t.Received)
	t.versions = append(t.versions, v)
}

func (t *Ticket) finish(s Status, errMsg string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status == Pending {
		t.status = s
		t.errMsg = errMsg
	}
}

func (t *Ticket) addCalls(n int) {
	t.mu.Lock()
	t.llmCalls += n
	t.mu.Unlock()
}

type TicketView struct {
	ID         string    `json:"id"`
	Status     Status    `json:"status"`
	ReceivedNs int64     `json:"received_unix_ns"`
	SLA        int64     `json:"sla_ns"`
	Versions   []Version `json:"versions"`
	LLMCalls   int       `json:"llm_calls"`
	Error      string    `json:"error,omitempty"`
	Latest     *Version  `json:"latest,omitempty"`
}

func (t *Ticket) View() TicketView {
	t.mu.Lock()
	defer t.mu.Unlock()
	v := TicketView{
		ID:         t.ID,
		Status:     t.status,
		ReceivedNs: t.Received.UnixNano(),
		SLA:        int64(t.Deadline.Sub(t.Received)),
		Versions:   append([]Version(nil), t.versions...),
		LLMCalls:   t.llmCalls,
		Error:      t.errMsg,
	}
	if n := len(t.versions); n > 0 {
		last := t.versions[n-1]
		v.Latest = &last
	}
	return v
}

type Store struct {
	mu   sync.RWMutex
	m    map[string]*Ticket
	list []*Ticket
	seq  atomic.Uint64
}

func NewStore() *Store { return &Store{m: map[string]*Ticket{}} }

func (s *Store) New(text string, sla time.Duration) *Ticket {
	n := s.seq.Add(1)
	now := time.Now()
	t := &Ticket{
		ID:       "m-" + strconv.FormatUint(n, 10),
		Text:     text,
		Received: now,
		Deadline: now.Add(sla),
		seq:      n,
		status:   Pending,
	}
	s.mu.Lock()
	s.m[t.ID] = t
	s.list = append(s.list, t)
	s.mu.Unlock()
	return t
}

func (s *Store) Get(id string) (*Ticket, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.m[id]
	return t, ok
}

func (s *Store) All() []*Ticket {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]*Ticket(nil), s.list...)
}

func (s *Store) Reset() {
	s.mu.Lock()
	s.m = map[string]*Ticket{}
	s.list = nil
	s.mu.Unlock()
}
