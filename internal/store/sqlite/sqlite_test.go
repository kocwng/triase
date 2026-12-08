package sqlite

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"triase/internal/llm"
	"triase/internal/pipeline"
	"triase/internal/triage"
)

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func rulesStub(string) triage.Result {
	return triage.Result{Category: triage.Lainnya, Urgency: triage.Rendah, Reply: "rules"}
}

// model menjawab setelah delay, atau menunggu sampai context dibatalkan kalau block=true.
type model struct {
	delay time.Duration
	block bool
}

func (m model) Triage(ctx context.Context, _ string) (triage.Result, llm.Meta, error) {
	if m.block {
		<-ctx.Done()
		return triage.Result{}, llm.Meta{Calls: 1}, errors.Join(llm.ErrUnavailable, ctx.Err())
	}
	time.Sleep(m.delay)
	return triage.Result{Category: triage.Refund, Urgency: triage.Sedang, Reply: "llm"}, llm.Meta{Calls: 1, Latency: m.delay}, nil
}

func cfg(st pipeline.Store) pipeline.Config {
	return pipeline.Config{Strategy: pipeline.TwoPass, Workers: 1, QueueSize: 10, SLA: time.Minute,
		CallTimeout: 10 * time.Second, Retries: 0, BreakerThreshold: 5, BreakerCooldown: time.Second, Store: st}
}

func wait(t *testing.T, st pipeline.Store, id string) pipeline.TicketView {
	t.Helper()
	for range 400 {
		tk, err := st.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if v := tk.View(); v.Status != pipeline.Pending {
			return v
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s still pending", id)
	return pipeline.TicketView{}
}

func TestIdempotentCreateAndRoundTrip(t *testing.T) {
	st := open(t, ":memory:")
	svc := pipeline.New(cfg(st), model{delay: time.Millisecond}, rulesStub)
	defer svc.Close()

	a, created, err := svc.Ingest("qontak", "msg-1", "halo min")
	if err != nil || !created {
		t.Fatalf("first ingest: created=%v err=%v", created, err)
	}
	b, created, err := svc.Ingest("qontak", "msg-1", "halo min (dikirim ulang)")
	if err != nil || created || b.ID != a.ID {
		t.Fatalf("duplicate must return %s, got %v created=%v err=%v", a.ID, b, created, err)
	}
	if _, created, _ := svc.Ingest("lain", "msg-1", "provider lain"); !created {
		t.Fatal("same message id from another provider is a different message")
	}

	v := wait(t, st, a.ID)
	if v.Provider != "qontak" || v.MessageID != "msg-1" || len(v.Versions) != 2 || v.Latest.Source != pipeline.FromLLM {
		t.Fatalf("stored view wrong: %+v", v)
	}
	got, _ := st.Get(a.ID)
	if got.Text != "halo min" {
		t.Fatalf("text = %q, the duplicate must not overwrite it", got.Text)
	}

	d := pipeline.Decision{Label: triage.Label{Category: triage.Refund, Urgency: triage.Tinggi, NeedsHuman: true}, ReplyUsed: "edited", At: time.Now()}
	if err := st.SaveDecision(a.ID, d); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveDecision("m-999", d); !errors.Is(err, pipeline.ErrNotFound) {
		t.Fatalf("decision for unknown id: %v", err)
	}
	got, _ = st.GetByExt("qontak", "msg-1")
	if got.View().Decision == nil || got.View().Decision.Urgency != triage.Tinggi {
		t.Fatalf("decision not stored: %+v", got.View().Decision)
	}
	// Save dari pipeline tidak boleh menghapus decision.
	if err := st.Save(got); err != nil {
		t.Fatal(err)
	}
	if got, _ = st.Get(a.ID); got.View().Decision == nil {
		t.Fatal("Save wiped the decision")
	}
}

func TestPendingWorkSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "triase.db")

	st := open(t, path)
	svc := pipeline.New(cfg(st), model{block: true}, rulesStub)
	var ids []string
	for i := range 3 {
		tk, err := svc.Submit(fmt.Sprintf("pesan %d", i))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, tk.ID)
	}
	time.Sleep(20 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	svc.Shutdown(ctx)
	cancel()
	st.Close()

	st2 := open(t, path)
	if n, _ := st2.CountPending(); n != 3 {
		t.Fatalf("after shutdown want 3 pending tickets on disk, got %d", n)
	}
	for _, id := range ids {
		tk, _ := st2.Get(id)
		if v := tk.View(); len(v.Versions) != 1 || v.Versions[0].Source != pipeline.FromRules {
			t.Fatalf("%s should still carry its rules version: %+v", id, v)
		}
	}

	svc2 := pipeline.New(cfg(st2), model{delay: time.Millisecond}, rulesStub)
	defer svc2.Close()
	n, err := svc2.Recover()
	if err != nil || n != 3 {
		t.Fatalf("recover: n=%d err=%v", n, err)
	}
	for _, id := range ids {
		v := wait(t, st2, id)
		if v.Latest.Source != pipeline.FromLLM || len(v.Versions) != 2 {
			t.Fatalf("%s after recovery: %+v", id, v.Versions)
		}
	}
	// ID baru tidak boleh bertabrakan dengan ID lama.
	tk, _ := svc2.Submit("pesan baru")
	for _, id := range ids {
		if tk.ID == id {
			t.Fatalf("new ticket reused id %s", id)
		}
	}
}

func TestEachPagesAndPurge(t *testing.T) {
	st := open(t, ":memory:")
	svc := pipeline.New(pipeline.Config{Strategy: pipeline.Degrade, Workers: 0, QueueSize: 0, SLA: time.Second, Store: st},
		model{}, rulesStub)
	defer svc.Close()
	for i := range 1203 {
		if _, err := svc.Submit(fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	var last uint64
	st.Each(func(tk *pipeline.Ticket) error {
		seq, _ := pipeline.SeqFromID(tk.ID)
		if seq <= last {
			t.Fatalf("Each out of order: %d after %d", seq, last)
		}
		last = seq
		n++
		return nil
	})
	if n != 1203 {
		t.Fatalf("Each saw %d tickets, want 1203", n)
	}
	purged, err := st.Purge(time.Now().Add(time.Second))
	if err != nil || purged != 1203 {
		t.Fatalf("purge: %d %v", purged, err)
	}
	if purged, _ := st.Purge(time.Now()); purged != 0 {
		t.Fatal("nothing left to purge")
	}
}

func TestOutboxOrderAndRetry(t *testing.T) {
	st := open(t, ":memory:")
	st.Push([]byte("a"))
	st.Push([]byte("b"))
	due, _ := st.Due(time.Now(), 10)
	if len(due) != 2 || string(due[0].Body) != "a" {
		t.Fatalf("due: %+v", due)
	}
	st.Retry(due[0].ID, 1, time.Now().Add(time.Hour))
	st.Ack(due[1].ID)
	if due, _ := st.Due(time.Now(), 10); len(due) != 0 {
		t.Fatalf("retried item must wait, acked item must be gone: %+v", due)
	}
	if n, _ := st.Len(); n != 1 {
		t.Fatalf("len %d", n)
	}
}
