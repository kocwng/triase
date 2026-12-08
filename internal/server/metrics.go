package server

import (
	"cmp"
	"net/http"
	"slices"

	"triase/internal/guard"
	"triase/internal/metrics"
)

/*
metrics menulis semua angka dalam format text exposition Prometheus. Label
yang dipakai cuma nilai dari himpunan tetap (source, result, reason) dan
nama provider yang terdaftar di config, jadi jumlah series-nya terbatas dan
tidak ada isi pesan yang bisa ikut terbawa.
*/
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	e := metrics.NewEncoder(w)
	c := &s.svc.C
	cfg := s.svc.Config()

	e.Header("triase_info", "gauge", "Konfigurasi yang sedang jalan.")
	e.Sample("triase_info", 1, "strategy", string(cfg.Strategy), "shadow", boolStr(s.cfg.Shadow))

	e.One("triase_messages_submitted_total", "counter", "Pesan yang diterima dan diserahkan ke strategy.", float64(c.Submitted.Load()))
	e.One("triase_messages_duplicate_total", "counter", "Webhook yang message_id-nya sudah pernah masuk.", float64(c.Duplicates.Load()))
	e.One("triase_messages_rejected_total", "counter", "Pesan yang ditolak karena queue penuh (strategy queue).", float64(c.Rejected.Load()))
	e.One("triase_messages_recovered_total", "counter", "Ticket pending yang diantrekan ulang waktu boot.", float64(c.Recovered.Load()))

	e.One("triase_queue_depth", "gauge", "Ticket yang sedang menunggu giliran ke LLM.", float64(s.svc.QueueLen()))
	e.One("triase_llm_inflight", "gauge", "Call ke LLM yang sedang berjalan.", float64(c.InFlight.Load()))
	if n, err := s.svc.Store.CountPending(); err == nil {
		e.One("triase_tickets_pending", "gauge", "Ticket yang belum selesai di storage.", float64(n))
	}

	e.Header("triase_answered_total", "counter", "Ticket selesai, menurut sumber jawaban terakhirnya.")
	e.Sample("triase_answered_total", float64(c.AnsweredLLM.Load()), "source", "llm")
	e.Sample("triase_answered_total", float64(c.AnsweredRules.Load()), "source", "rules")
	e.Sample("triase_answered_total", float64(c.AnsweredNone.Load()), "source", "none")

	e.Header("triase_fallback_total", "counter", "Ticket yang tidak dikirim ke LLM, menurut alasannya.")
	e.Sample("triase_fallback_total", float64(c.Overflow.Load()), "reason", "overflow")
	e.Sample("triase_fallback_total", float64(c.Expired.Load()), "reason", "deadline")
	e.Sample("triase_fallback_total", float64(c.BreakerRej.Load()), "reason", "breaker")

	e.Header("triase_llm_results_total", "counter", "Hasil percobaan triage ke LLM (sudah termasuk repair).")
	e.Sample("triase_llm_results_total", float64(c.LLMOK.Load()), "result", "ok")
	e.Sample("triase_llm_results_total", float64(c.LLMFail.Load()), "result", "fail")
	e.One("triase_llm_http_requests_total", "counter", "HTTP request ke llama-server.", float64(c.LLMCalls.Load()))
	s.svc.LLMLatency.Write(e, "triase_llm_latency_seconds", "Latency satu percobaan triage ke LLM.")

	state := s.svc.Breaker.State()
	e.One("triase_breaker_state", "gauge", "Circuit breaker: 0 closed, 1 open, 2 half-open.", float64(state))
	e.Header("triase_breaker_open", "gauge", "1 kalau breaker sedang tidak menutup.")
	e.Sample("triase_breaker_open", b2f(state != guard.Closed))
	e.One("triase_breaker_trips_total", "counter", "Berapa kali breaker terbuka.", float64(s.svc.Breaker.Trips()))

	e.One("triase_store_errors_total", "counter", "Gagal menulis ke storage.", float64(c.StoreErrors.Load()))
	e.One("triase_purged_tickets_total", "counter", "Ticket yang dihapus karena melewati retention.", float64(s.purged.Load()))
	e.One("triase_ratelimited_total", "counter", "Request yang ditolak rate limit per IP.", float64(s.rateLimited.Load()))

	s.hookMu.Lock()
	keys := make([][2]string, 0, len(s.hookCounts))
	for k := range s.hookCounts {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b [2]string) int {
		if a[0] != b[0] {
			return cmp.Compare(a[0], b[0])
		}
		return cmp.Compare(a[1], b[1])
	})
	e.Header("triase_webhook_requests_total", "counter", "Webhook masuk per provider dan hasilnya.")
	for _, k := range keys {
		e.Sample("triase_webhook_requests_total", float64(s.hookCounts[k]), "provider", k[0], "result", k[1])
	}
	s.hookMu.Unlock()

	e.One("triase_callback_shadow_skipped_total", "counter", "Callback yang tidak dikirim karena shadow mode.", float64(s.shadowSkipped.Load()))
	e.One("triase_callback_enqueue_errors_total", "counter", "Callback yang gagal ditulis ke outbox.", float64(s.callbackErrs.Load()))
	if d := s.callback; d != nil {
		e.Header("triase_callbacks_total", "counter", "Pengiriman callback ke helpdesk.")
		e.Sample("triase_callbacks_total", float64(d.Sent.Load()), "result", "sent")
		e.Sample("triase_callbacks_total", float64(d.Failed.Load()), "result", "failed")
		e.Sample("triase_callbacks_total", float64(d.Dropped.Load()), "result", "dropped")
		if n, err := d.Outbox.Len(); err == nil {
			e.One("triase_callback_outbox_depth", "gauge", "Callback yang belum terkirim.", float64(n))
		}
	}
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
