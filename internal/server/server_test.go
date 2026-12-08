package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"triase/internal/hook"
	"triase/internal/llm"
	"triase/internal/pipeline"
	"triase/internal/triage"
)

const secret = "rahasia-helpdesk-0123456789"

type model struct{}

func (model) Triage(ctx context.Context, _ string) (triage.Result, llm.Meta, error) {
	time.Sleep(5 * time.Millisecond)
	return triage.Result{Category: triage.Refund, Urgency: triage.Sedang, Reply: "llm"}, llm.Meta{Calls: 1, Latency: 5 * time.Millisecond}, nil
}

func rulesStub(string) triage.Result {
	return triage.Result{Category: triage.Lainnya, Urgency: triage.Rendah, Reply: "rules"}
}

type env struct {
	srv  *Server
	svc  *pipeline.Service
	http *httptest.Server
}

func setup(t *testing.T, c Config, cb *hook.Dispatcher) *env {
	t.Helper()
	if c.WebhookSecrets == nil {
		c.WebhookSecrets = map[string][]byte{"qontak": []byte(secret)}
	}
	var srv *Server
	pc := pipeline.Config{Strategy: pipeline.TwoPass, Workers: 2, QueueSize: 10, SLA: 5 * time.Second,
		CallTimeout: time.Second, BreakerThreshold: 5, BreakerCooldown: time.Second,
		OnChange: func(tk *pipeline.Ticket, ev pipeline.Event) { srv.Notify(tk, ev) }}
	svc := pipeline.New(pc, model{}, rulesStub)
	srv = New(c, svc, cb)
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { hs.Close(); svc.Close() })
	return &env{srv: srv, svc: svc, http: hs}
}

func (e *env) req(t *testing.T, method, path, token, body string, hdr ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, e.http.URL+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

func (e *env) hook(t *testing.T, provider string, v any, ts time.Time, key string) (*http.Response, pipeline.TicketView) {
	t.Helper()
	body, _ := json.Marshal(v)
	resp, raw := e.req(t, "POST", "/v1/webhooks/"+provider, "", string(body),
		hook.HeaderTimestamp, strconv.FormatInt(ts.Unix(), 10),
		hook.HeaderSignature, hook.Sign([]byte(key), ts.Unix(), body))
	var view pipeline.TicketView
	json.Unmarshal([]byte(raw), &view)
	return resp, view
}

func waitDone(t *testing.T, st pipeline.Store, id string) {
	t.Helper()
	for range 200 {
		if tk, _ := st.Get(id); tk != nil && tk.Status() != pipeline.Pending {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s still pending", id)
}

func TestAuth(t *testing.T) {
	e := setup(t, Config{APIToken: "api-token", AdminToken: "admin-token"}, nil)
	if r, _ := e.req(t, "POST", "/v1/messages", "", `{"text":"halo"}`); r.StatusCode != 401 {
		t.Fatalf("no token: %d", r.StatusCode)
	}
	if r, _ := e.req(t, "POST", "/v1/messages", "salah", `{"text":"halo"}`); r.StatusCode != 401 {
		t.Fatalf("wrong token: %d", r.StatusCode)
	}
	r, body := e.req(t, "POST", "/v1/messages", "api-token", `{"text":"halo"}`)
	if r.StatusCode != 202 {
		t.Fatalf("good token: %d %s", r.StatusCode, body)
	}
	var v pipeline.TicketView
	json.Unmarshal([]byte(body), &v)
	if r, _ := e.req(t, "GET", "/v1/messages/"+v.ID, "", ""); r.StatusCode != 401 {
		t.Fatalf("read without token: %d", r.StatusCode)
	}
	if r, _ := e.req(t, "GET", "/v1/messages/"+v.ID, "api-token", ""); r.StatusCode != 200 {
		t.Fatalf("read with token: %d", r.StatusCode)
	}
	// Token API tidak membuka admin.
	if r, _ := e.req(t, "GET", "/admin/stats", "api-token", ""); r.StatusCode != 401 {
		t.Fatalf("admin with api token: %d", r.StatusCode)
	}
	if r, _ := e.req(t, "GET", "/admin/stats", "admin-token", ""); r.StatusCode != 200 {
		t.Fatalf("admin with admin token: %d", r.StatusCode)
	}
}

func TestAdminDisabledWithoutToken(t *testing.T) {
	e := setup(t, Config{}, nil)
	for _, p := range []string{"/admin/stats", "/admin/dump", "/admin/export"} {
		if r, _ := e.req(t, "GET", p, "apa-saja", ""); r.StatusCode != 404 {
			t.Errorf("%s: %d, want 404", p, r.StatusCode)
		}
	}
	if r, _ := e.req(t, "POST", "/admin/reset", "", ""); r.StatusCode != 404 {
		t.Errorf("reset: %d", r.StatusCode)
	}
}

func TestBodyLimitAndRateLimit(t *testing.T) {
	now := time.Unix(1000, 0)
	lim := &Limiter{Rate: 1, Burst: 2, Now: func() time.Time { return now }}
	e := setup(t, Config{MaxBody: 100, Limiter: lim}, nil)
	if r, _ := e.req(t, "POST", "/v1/messages", "", `{"text":"`+strings.Repeat("a", 200)+`"}`); r.StatusCode != 413 {
		t.Fatalf("oversized body: %d", r.StatusCode)
	}
	if r, _ := e.req(t, "POST", "/v1/messages", "", `{"text":"x"}`); r.StatusCode != 202 {
		t.Fatalf("second request within burst: %d", r.StatusCode)
	}
	r, _ := e.req(t, "POST", "/v1/messages", "", `{"text":"x"}`)
	if r.StatusCode != 429 || r.Header.Get("Retry-After") == "" {
		t.Fatalf("over the limit: %d", r.StatusCode)
	}
	// Webhook tidak kena rate limit: helpdesk memang mengirim banyak waktu banjir.
	for i := range 5 {
		if r, _ := e.hook(t, "qontak", WebhookBody{MessageID: strconv.Itoa(i), Text: "x"}, time.Now(), secret); r.StatusCode != 202 {
			t.Fatalf("webhook %d: %d", i, r.StatusCode)
		}
	}
	now = now.Add(time.Second)
	if r, _ := e.req(t, "POST", "/v1/messages", "", `{"text":"x"}`); r.StatusCode != 202 {
		t.Fatalf("after refill: %d", r.StatusCode)
	}
}

func TestWebhookSignatureAndIdempotency(t *testing.T) {
	e := setup(t, Config{}, nil)
	msg := WebhookBody{Event: EventMessageCreated, MessageID: "abc-1", Text: "min saldo kepotong 2x"}

	if r, _ := e.hook(t, "zendesk", msg, time.Now(), secret); r.StatusCode != 404 {
		t.Fatalf("unknown provider: %d", r.StatusCode)
	}
	if r, _ := e.hook(t, "qontak", msg, time.Now(), "secret-yang-salah-sekali"); r.StatusCode != 401 {
		t.Fatalf("wrong key: %d", r.StatusCode)
	}
	if r, _ := e.hook(t, "qontak", msg, time.Now().Add(-time.Hour), secret); r.StatusCode != 401 {
		t.Fatalf("stale timestamp: %d", r.StatusCode)
	}
	if r, _ := e.req(t, "POST", "/v1/webhooks/qontak", "", `{"message_id":"x","text":"y"}`); r.StatusCode != 401 {
		t.Fatalf("unsigned: %d", r.StatusCode)
	}

	r, first := e.hook(t, "qontak", msg, time.Now(), secret)
	if r.StatusCode != 202 || first.ID == "" || first.MessageID != "abc-1" || first.Latest == nil {
		t.Fatalf("first delivery: %d %+v", r.StatusCode, first)
	}
	r, again := e.hook(t, "qontak", msg, time.Now(), secret)
	if r.StatusCode != 200 || again.ID != first.ID || r.Header.Get("Idempotent-Replay") != "true" {
		t.Fatalf("duplicate delivery: %d %+v", r.StatusCode, again)
	}
	if e.svc.C.Submitted.Load() != 1 {
		t.Fatalf("duplicate must not be queued again, submitted=%d", e.svc.C.Submitted.Load())
	}

	// Concurrent duplicate deliveries still yield exactly one ticket.
	var wg sync.WaitGroup
	ids := make([]string, 8)
	for i := range ids {
		wg.Go(func() {
			_, v := e.hook(t, "qontak", WebhookBody{MessageID: "race", Text: "x"}, time.Now(), secret)
			ids[i] = v.ID
		})
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] || id == "" {
			t.Fatalf("concurrent duplicates got different tickets: %v", ids)
		}
	}
}

func TestDecisionAndExport(t *testing.T) {
	e := setup(t, Config{AdminToken: "adm", Shadow: true}, nil)
	_, v := e.hook(t, "qontak", WebhookBody{MessageID: "m1", Text: "VA 8808123456789 udah bayar, email dina@example.com"}, time.Now(), secret)
	e.hook(t, "qontak", WebhookBody{MessageID: "m2", Text: "jam berapa gate buka"}, time.Now(), secret)
	waitDone(t, e.svc.Store, v.ID)

	bad := WebhookBody{Event: EventTicketResolved, MessageID: "m1", Decision: &DecisionInput{Category: "bukan", Urgency: triage.Tinggi}}
	if r, _ := e.hook(t, "qontak", bad, time.Now(), secret); r.StatusCode != 422 {
		t.Fatalf("invalid category: %d", r.StatusCode)
	}
	unknown := WebhookBody{Event: EventTicketResolved, MessageID: "tidak-ada", Decision: &DecisionInput{Category: triage.Info, Urgency: triage.Rendah}}
	if r, _ := e.hook(t, "qontak", unknown, time.Now(), secret); r.StatusCode != 404 {
		t.Fatalf("decision for unknown message: %d", r.StatusCode)
	}
	oid := "wt-1a3c5e7g"
	good := WebhookBody{Event: EventTicketResolved, MessageID: "m1", Decision: &DecisionInput{
		Category: triage.Pembayaran, Urgency: triage.Tinggi, OrderID: &oid, NeedsHuman: true, ReplyUsed: "edited"}}
	r, view := e.hook(t, "qontak", good, time.Now(), secret)
	if r.StatusCode != 200 || view.Decision == nil || *view.Decision.OrderID != "WT-1A3C5E7G" {
		t.Fatalf("decision: %d %+v", r.StatusCode, view.Decision)
	}

	_, body := e.req(t, "GET", "/admin/export?text=1", "adm", "")
	rows := parseRows(t, body)
	if len(rows) != 1 || rows[0].MessageID != "m1" || rows[0].Label.Category != triage.Pembayaran ||
		rows[0].Triage == nil || rows[0].Tags[0] != "shadow" || rows[0].ReplyUsed != "edited" {
		t.Fatalf("export with decisions only: %s", body)
	}
	if strings.Contains(body, "8808123456789") || strings.Contains(body, "dina@example.com") || !strings.Contains(body, "[email]") {
		t.Fatalf("export text must be masked: %s", body)
	}
	_, body = e.req(t, "GET", "/admin/export?all=1", "adm", "")
	if rows := parseRows(t, body); len(rows) != 2 || rows[0].Text != "" {
		t.Fatalf("all=1 without text=1: %s", body)
	}
}

func parseRows(t *testing.T, body string) []ExportRow {
	t.Helper()
	var out []ExportRow
	sc := bufio.NewScanner(strings.NewReader(body))
	for sc.Scan() {
		var r ExportRow
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("bad row %q: %v", sc.Text(), err)
		}
		out = append(out, r)
	}
	return out
}

type receiver struct {
	mu     sync.Mutex
	bodies []CallbackBody
	bad    int
}

func (rc *receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if hook.Verify([]byte("callback-secret"), r.Header.Get(hook.HeaderTimestamp), r.Header.Get(hook.HeaderSignature), b, time.Now(), time.Minute) != nil {
		rc.bad++
		w.WriteHeader(401)
		return
	}
	var cb CallbackBody
	json.Unmarshal(b, &cb)
	rc.bodies = append(rc.bodies, cb)
}

func (rc *receiver) events() []CallbackBody {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]CallbackBody(nil), rc.bodies...)
}

func TestCallbackAndShadow(t *testing.T) {
	for _, shadow := range []bool{false, true} {
		rc := &receiver{}
		hs := httptest.NewServer(rc)
		d := &hook.Dispatcher{URL: hs.URL, Secret: []byte("callback-secret"), Outbox: &hook.MemOutbox{}}
		e := setup(t, Config{Shadow: shadow}, d)

		_, v := e.hook(t, "qontak", WebhookBody{MessageID: "cb-1", Text: "tiket belum masuk"}, time.Now(), secret)
		e.req(t, "POST", "/v1/messages", "", `{"text":"tanpa provider, tanpa callback"}`)
		waitDone(t, e.svc.Store, v.ID)
		time.Sleep(20 * time.Millisecond)
		d.Flush(context.Background())
		hs.Close()

		got := rc.events()
		if shadow {
			if len(got) != 0 || e.srv.shadowSkipped.Load() == 0 {
				t.Fatalf("shadow mode must not call back: %d events, skipped=%d", len(got), e.srv.shadowSkipped.Load())
			}
			continue
		}
		if rc.bad != 0 {
			t.Fatal("callback signature did not verify")
		}
		var evs []string
		for _, cb := range got {
			if cb.Ticket.ID != v.ID {
				t.Fatalf("callback for a ticket without provider: %+v", cb)
			}
			evs = append(evs, string(cb.Event)+":"+string(cb.Ticket.Latest.Source))
		}
		want := "triage.updated:rules triage.updated:llm triage.completed:llm"
		if strings.Join(evs, " ") != want {
			t.Fatalf("callbacks %v, want %s", evs, want)
		}
	}
}

func TestDispatcherRetriesAndDrops(t *testing.T) {
	calls := 0
	code := 503
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(code)
	}))
	defer hs.Close()
	now := time.Unix(1000, 0)
	ob := &hook.MemOutbox{}
	d := &hook.Dispatcher{URL: hs.URL, Secret: []byte("s"), Outbox: ob, MaxAttempts: 3, Now: func() time.Time { return now }}
	ob.Push([]byte(`{}`))
	ob.Retry(1, 0, now)
	d.Flush(context.Background())
	if calls != 1 || d.Failed.Load() != 1 {
		t.Fatalf("first try: calls=%d", calls)
	}
	d.Flush(context.Background())
	if calls != 1 {
		t.Fatal("must wait for backoff before retrying")
	}
	now = now.Add(time.Hour)
	d.Flush(context.Background())
	now = now.Add(time.Hour)
	d.Flush(context.Background())
	if calls != 3 || d.Dropped.Load() != 1 {
		t.Fatalf("after max attempts: calls=%d dropped=%d", calls, d.Dropped.Load())
	}
	if n, _ := ob.Len(); n != 0 {
		t.Fatal("dropped item must leave the outbox")
	}

	code = 400
	ob.Push([]byte(`{}`))
	ob.Retry(2, 0, now)
	d.Flush(context.Background())
	if d.Dropped.Load() != 2 {
		t.Fatal("4xx is permanent, no retry")
	}
}

func TestMetricsAndHealth(t *testing.T) {
	e := setup(t, Config{MetricsToken: "m"}, nil)
	_, v := e.hook(t, "qontak", WebhookBody{MessageID: "x", Text: "saldo kepotong rahasia-sekali 081234567890"}, time.Now(), secret)
	waitDone(t, e.svc.Store, v.ID)
	if r, _ := e.req(t, "GET", "/metrics", "", ""); r.StatusCode != 401 {
		t.Fatalf("metrics without token: %d", r.StatusCode)
	}
	r, body := e.req(t, "GET", "/metrics", "m", "")
	if r.StatusCode != 200 {
		t.Fatal(r.StatusCode)
	}
	for _, want := range []string{
		`triase_answered_total{source="llm"} 1`,
		`triase_webhook_requests_total{provider="qontak",result="accepted"} 1`,
		"triase_queue_depth 0",
		"triase_breaker_state 0",
		`triase_llm_latency_seconds_bucket{le="+Inf"} 1`,
		`triase_info{strategy="twopass",shadow="false"} 1`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("metrics missing %q", want)
		}
	}
	if strings.Contains(body, "rahasia-sekali") || strings.Contains(body, "081234567890") {
		t.Fatal("message text leaked into metrics")
	}

	if r, _ := e.req(t, "GET", "/readyz", "", ""); r.StatusCode != 200 {
		t.Fatalf("readyz: %d", r.StatusCode)
	}
	e.srv.SetDraining()
	if r, _ := e.req(t, "GET", "/readyz", "", ""); r.StatusCode != 503 {
		t.Fatalf("readyz while draining: %d", r.StatusCode)
	}
	if r, _ := e.req(t, "GET", "/healthz", "", ""); r.StatusCode != 200 {
		t.Fatalf("healthz: %d", r.StatusCode)
	}
}
