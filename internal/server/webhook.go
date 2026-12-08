package server

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"time"
	"unicode/utf8"

	"triase/internal/hook"
	"triase/internal/pipeline"
	"triase/internal/triage"
)

const (
	EventMessageCreated = "message.created"
	EventTicketResolved = "ticket.resolved"
	maxMessageIDLen     = 128
)

/*
WebhookBody adalah bentuk JSON generik yang diterima POST /v1/webhooks/{provider}.
Helpdesk yang formatnya lain cukup dipasangi adapter kecil yang mengubah
payload-nya ke bentuk ini dan menandatanganinya.

	{"event": "message.created", "message_id": "abc-123", "text": "min saldo kepotong"}
	{"event": "ticket.resolved", "message_id": "abc-123",
	 "decision": {"category": "pembayaran", "urgency": "tinggi", "order_id": null,
	              "needs_human": true, "reply_used": "edited"}}
*/
type WebhookBody struct {
	Event     string         `json:"event"`
	MessageID string         `json:"message_id"`
	Text      string         `json:"text"`
	Decision  *DecisionInput `json:"decision"`
}

type DecisionInput struct {
	Category   triage.Category `json:"category"`
	Urgency    triage.Urgency  `json:"urgency"`
	OrderID    *string         `json:"order_id"`
	NeedsHuman bool            `json:"needs_human"`
	ReplyUsed  string          `json:"reply_used"`
}

func (s *Server) countHook(provider, result string) {
	s.hookMu.Lock()
	s.hookCounts[[2]string{provider, result}]++
	s.hookMu.Unlock()
}

func (s *Server) webhook(w http.ResponseWriter, r *http.Request) {
	provider := r.PathValue("provider")
	secret, ok := s.cfg.WebhookSecrets[provider]
	if !ok {
		// Tidak dihitung per provider: nama dari path ini bebas diisi siapa saja.
		writeError(w, http.StatusNotFound, "unknown provider")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBody))
	if err != nil {
		s.countHook(provider, "too_large")
		writeError(w, http.StatusRequestEntityTooLarge, "body too large")
		return
	}
	if err := hook.Verify(secret, r.Header.Get(hook.HeaderTimestamp), r.Header.Get(hook.HeaderSignature), body, time.Now(), s.cfg.WebhookTolerance); err != nil {
		s.countHook(provider, "bad_signature")
		slog.Warn("webhook rejected", "provider", provider, "reason", err)
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	var in WebhookBody
	if err := json.Unmarshal(body, &in); err != nil {
		s.countHook(provider, "bad_request")
		writeError(w, http.StatusBadRequest, "body is not valid JSON")
		return
	}
	if in.MessageID == "" || len(in.MessageID) > maxMessageIDLen {
		s.countHook(provider, "bad_request")
		writeError(w, http.StatusBadRequest, "message_id is required (max 128 bytes)")
		return
	}
	switch in.Event {
	case "", EventMessageCreated:
		s.hookMessage(w, provider, in)
	case EventTicketResolved:
		s.hookDecision(w, provider, in)
	default:
		s.countHook(provider, "bad_request")
		writeError(w, http.StatusBadRequest, "event must be message.created or ticket.resolved")
	}
}

func (s *Server) hookMessage(w http.ResponseWriter, provider string, in WebhookBody) {
	if in.Text == "" {
		s.countHook(provider, "bad_request")
		writeError(w, http.StatusBadRequest, "text is required")
		return
	}
	/*
		Pesan yang terlalu panjang dipotong, bukan ditolak. Kalau ditolak
		dengan 4xx, helpdesk berhenti mengirim dan pesannya tidak pernah
		ter-triage. Agent tetap membaca teks lengkapnya di helpdesk.
	*/
	text := in.Text
	if utf8.RuneCountInString(text) > s.cfg.MaxMessageRunes {
		text = string([]rune(text)[:s.cfg.MaxMessageRunes])
	}
	t, created, err := s.svc.Ingest(provider, in.MessageID, text)
	w.Header().Set("X-Triase-Shadow", boolStr(s.cfg.Shadow))
	switch {
	case errors.Is(err, pipeline.ErrQueueFull):
		s.countHook(provider, "queue_full")
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusServiceUnavailable, t.View())
	case err != nil:
		s.countHook(provider, "error")
		slog.Error("webhook ingest failed", "provider", provider, "err", err)
		writeError(w, http.StatusInternalServerError, "could not store message")
	case !created:
		s.countHook(provider, "duplicate")
		w.Header().Set("Idempotent-Replay", "true")
		writeJSON(w, http.StatusOK, t.View())
	default:
		s.countHook(provider, "accepted")
		writeJSON(w, http.StatusAccepted, t.View())
	}
}

func (s *Server) hookDecision(w http.ResponseWriter, provider string, in WebhookBody) {
	d := in.Decision
	if d == nil {
		s.countHook(provider, "bad_request")
		writeError(w, http.StatusBadRequest, "decision is required for ticket.resolved")
		return
	}
	if d.OrderID != nil {
		id := triage.CanonicalOrderID(*d.OrderID)
		d.OrderID = &id
	}
	label := triage.Label{Category: d.Category, Urgency: d.Urgency, OrderID: d.OrderID, NeedsHuman: d.NeedsHuman}
	if err := triage.ValidateLabel(label); err != nil || !slices.Contains(pipeline.ReplyUsedValues, d.ReplyUsed) {
		s.countHook(provider, "bad_request")
		msg := "reply_used must be one of as_is, edited, own, none"
		if err != nil {
			msg = err.Error()
		}
		writeError(w, http.StatusUnprocessableEntity, msg)
		return
	}
	t, err := s.svc.Store.GetByExt(provider, in.MessageID)
	if errors.Is(err, pipeline.ErrNotFound) {
		s.countHook(provider, "unknown_message")
		writeError(w, http.StatusNotFound, "no ticket for this message_id")
		return
	}
	if err == nil {
		err = s.svc.Store.SaveDecision(t.ID, pipeline.Decision{Label: label, ReplyUsed: d.ReplyUsed, At: time.Now().UTC()})
	}
	if err == nil {
		t, err = s.svc.Store.Get(t.ID)
	}
	if err != nil {
		s.countHook(provider, "error")
		slog.Error("saving decision failed", "provider", provider, "err", err)
		writeError(w, http.StatusInternalServerError, "could not store decision")
		return
	}
	s.countHook(provider, "decision")
	writeJSON(w, http.StatusOK, t.View())
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
