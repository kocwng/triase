package pipeline

import (
	"strconv"
	"strings"
	"sync"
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

/*
Decision adalah keputusan akhir agent CS yang dikirim balik oleh helpdesk.
Bentuknya sama dengan label di dataset, jadi hasil shadow mode bisa langsung
dibandingkan dengan aturan di data/LABELING.md. ReplyUsed mencatat apa yang
terjadi dengan draf balasan: dipakai apa adanya, diedit, atau diganti.
*/
type Decision struct {
	triage.Label
	ReplyUsed string    `json:"reply_used,omitempty"`
	At        time.Time `json:"decided_at"`
}

var ReplyUsedValues = []string{"", "as_is", "edited", "own", "none"}

type Ticket struct {
	ID       string
	Provider string // nama provider webhook, kosong kalau masuk lewat POST /v1/messages
	ExtID    string // message id dari provider, kunci idempotency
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
	decision *Decision
}

func newTicket(provider, extID, text string, sla time.Duration) *Ticket {
	now := time.Now()
	return &Ticket{
		Provider: provider,
		ExtID:    extID,
		Text:     text,
		Received: now,
		Deadline: now.Add(sla),
		status:   Pending,
	}
}

// Assign dipanggil oleh Store waktu Create untuk memberi nomor urut dan ID.
func (t *Ticket) Assign(seq uint64) {
	t.seq = seq
	t.ID = "m-" + strconv.FormatUint(seq, 10)
}

// SeqFromID kebalikan dari Assign. ok=false kalau bentuk ID-nya bukan m-<angka>.
func SeqFromID(id string) (uint64, bool) {
	n, err := strconv.ParseUint(strings.TrimPrefix(id, "m-"), 10, 64)
	return n, err == nil && strings.HasPrefix(id, "m-")
}

func (t *Ticket) addVersion(v Version) {
	t.mu.Lock()
	defer t.mu.Unlock()
	v.At = time.Since(t.Received)
	t.versions = append(t.versions, v)
}

// finish returns false when the ticket had already left Pending.
func (t *Ticket) finish(s Status, errMsg string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status != Pending {
		return false
	}
	t.status = s
	t.errMsg = errMsg
	return true
}

func (t *Ticket) reopen() {
	t.mu.Lock()
	t.status = Pending
	t.errMsg = ""
	t.mu.Unlock()
}

func (t *Ticket) addCalls(n int) {
	t.mu.Lock()
	t.llmCalls += n
	t.mu.Unlock()
}

func (t *Ticket) Status() Status {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status
}

func (t *Ticket) latest() (Version, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if n := len(t.versions); n > 0 {
		return t.versions[n-1], true
	}
	return Version{}, false
}

func (t *Ticket) SetDecision(d Decision) {
	t.mu.Lock()
	t.decision = &d
	t.mu.Unlock()
}

type TicketView struct {
	ID         string    `json:"id"`
	Provider   string    `json:"provider,omitempty"`
	MessageID  string    `json:"message_id,omitempty"`
	Status     Status    `json:"status"`
	ReceivedNs int64     `json:"received_unix_ns"`
	SLA        int64     `json:"sla_ns"`
	Versions   []Version `json:"versions"`
	LLMCalls   int       `json:"llm_calls"`
	Error      string    `json:"error,omitempty"`
	Latest     *Version  `json:"latest,omitempty"`
	Decision   *Decision `json:"decision,omitempty"`
}

func (t *Ticket) View() TicketView {
	t.mu.Lock()
	defer t.mu.Unlock()
	v := TicketView{
		ID:         t.ID,
		Provider:   t.Provider,
		MessageID:  t.ExtID,
		Status:     t.status,
		ReceivedNs: t.Received.UnixNano(),
		SLA:        int64(t.Deadline.Sub(t.Received)),
		Versions:   append([]Version(nil), t.versions...),
		LLMCalls:   t.llmCalls,
		Error:      t.errMsg,
		Decision:   t.decision,
	}
	if n := len(t.versions); n > 0 {
		last := t.versions[n-1]
		v.Latest = &last
	}
	return v
}

/*
Record adalah bentuk ticket yang disimpan ke storage. Ticket sendiri punya
mutex dan field private, jadi implementasi Store di package lain menyimpan
dan memuat lewat Record, bukan lewat Ticket langsung.
*/
type Record struct {
	ID       string
	Seq      uint64
	Provider string
	ExtID    string
	Text     string
	Received time.Time
	Deadline time.Time
	Prio     int
	Status   Status
	Versions []Version
	LLMCalls int
	Err      string
	Decision *Decision
}

func (t *Ticket) Record() Record {
	t.mu.Lock()
	defer t.mu.Unlock()
	return Record{
		ID: t.ID, Seq: t.seq, Provider: t.Provider, ExtID: t.ExtID, Text: t.Text,
		Received: t.Received, Deadline: t.Deadline, Prio: t.prio,
		Status: t.status, Versions: append([]Version(nil), t.versions...),
		LLMCalls: t.llmCalls, Err: t.errMsg, Decision: t.decision,
	}
}

func FromRecord(r Record) *Ticket {
	t := &Ticket{
		Provider: r.Provider, ExtID: r.ExtID, Text: r.Text,
		Received: r.Received, Deadline: r.Deadline, prio: r.Prio,
		status: r.Status, versions: r.Versions, llmCalls: r.LLMCalls,
		errMsg: r.Err, decision: r.Decision,
	}
	t.Assign(r.Seq)
	return t
}
