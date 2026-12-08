package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"triase/internal/pipeline"
	"triase/internal/privacy"
	"triase/internal/triage"
)

func (s *Server) adminStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.stats())
}

func (s *Server) adminDump(w http.ResponseWriter, r *http.Request) {
	var views []pipeline.TicketView
	if err := s.svc.Store.Each(func(t *pipeline.Ticket) error {
		views = append(views, t.View())
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "store error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"config": cfgView(s.svc.Config()), "stats": s.stats(), "tickets": views})
}

func (s *Server) adminReset(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.Store.Reset(); err != nil {
		writeError(w, http.StatusInternalServerError, "store error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

/*
ExportRow satu baris JSONL hasil GET /admin/export. Field id, text, label,
dan tags sengaja sama dengan baris di data/*.jsonl, jadi file export dengan
?text=1 bisa langsung dipakai cmd/eval:

	go run ./cmd/eval -provider rules -data shadow.jsonl

label diisi dari keputusan akhir agent. Baris tanpa keputusan cuma ikut
kalau diminta dengan ?all=1, dan baris itu jangan dipakai untuk scoring.
*/
type ExportRow struct {
	ID         string          `json:"id"`
	Provider   string          `json:"provider,omitempty"`
	MessageID  string          `json:"message_id,omitempty"`
	ReceivedAt time.Time       `json:"received_at"`
	Text       string          `json:"text,omitempty"`
	Label      *triage.Label   `json:"label,omitempty"`
	ReplyUsed  string          `json:"reply_used,omitempty"`
	Status     pipeline.Status `json:"status"`
	Source     pipeline.Source `json:"source,omitempty"`
	Triage     *triage.Result  `json:"triage,omitempty"`
	Tags       []string        `json:"tags"`
}

func (s *Server) adminExport(w http.ResponseWriter, r *http.Request) {
	withText := r.URL.Query().Get("text") == "1"
	all := r.URL.Query().Get("all") == "1"
	tag := "live"
	if s.cfg.Shadow {
		tag = "shadow"
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", `attachment; filename="triase-export.jsonl"`)
	enc := json.NewEncoder(w)
	err := s.svc.Store.Each(func(t *pipeline.Ticket) error {
		v := t.View()
		if v.Decision == nil && !all {
			return nil
		}
		row := ExportRow{
			ID: v.ID, Provider: v.Provider, MessageID: v.MessageID,
			ReceivedAt: time.Unix(0, v.ReceivedNs).UTC(), Status: v.Status, Tags: []string{tag},
		}
		if withText {
			row.Text = privacy.Mask(t.Text)
		}
		if v.Decision != nil {
			l := v.Decision.Label
			row.Label, row.ReplyUsed = &l, v.Decision.ReplyUsed
		}
		if v.Latest != nil {
			res := v.Latest.Result
			row.Source, row.Triage = v.Latest.Source, &res
		}
		return enc.Encode(row)
	})
	if err != nil {
		slog.Error("export failed", "err", err)
	}
}

func (s *Server) stats() map[string]any {
	svc := s.svc
	pending, err := svc.Store.CountPending()
	if err != nil {
		pending = -1
	}
	return map[string]any{
		"submitted":        svc.C.Submitted.Load(),
		"rejected":         svc.C.Rejected.Load(),
		"duplicates":       svc.C.Duplicates.Load(),
		"recovered":        svc.C.Recovered.Load(),
		"pending":          pending,
		"queue_len":        svc.QueueLen(),
		"in_flight":        svc.C.InFlight.Load(),
		"llm_ok":           svc.C.LLMOK.Load(),
		"llm_fail":         svc.C.LLMFail.Load(),
		"llm_http_calls":   svc.C.LLMCalls.Load(),
		"to_rules":         svc.C.ToRules.Load(),
		"overflow":         svc.C.Overflow.Load(),
		"skipped_deadline": svc.C.Expired.Load(),
		"breaker_rejected": svc.C.BreakerRej.Load(),
		"breaker_state":    svc.Breaker.State().String(),
		"breaker_trips":    svc.Breaker.Trips(),
		"llm_p90_ms":       svc.Window.Quantile(0.9).Milliseconds(),
		"answered_llm":     svc.C.AnsweredLLM.Load(),
		"answered_rules":   svc.C.AnsweredRules.Load(),
		"shadow":           s.cfg.Shadow,
	}
}

func cfgView(c pipeline.Config) map[string]any {
	return map[string]any{
		"strategy":          c.Strategy,
		"workers":           c.Workers,
		"queue_size":        c.QueueSize,
		"sla_ms":            c.SLA.Milliseconds(),
		"call_timeout_ms":   c.CallTimeout.Milliseconds(),
		"retries":           c.Retries,
		"breaker_threshold": c.BreakerThreshold,
		"breaker_cooldown":  c.BreakerCooldown.String(),
	}
}
