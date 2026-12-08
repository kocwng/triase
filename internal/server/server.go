/*
Package server berisi HTTP API Triase: endpoint pesan, webhook dari
helpdesk, endpoint admin, metrics, dan health check. Pipeline-nya sendiri
tidak tahu soal HTTP; package ini yang menyambungkan pipeline ke dunia luar
dan menegakkan auth, batas ukuran request, rate limit, dan shadow mode.
*/
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"triase/internal/hook"
	"triase/internal/pipeline"
)

type Config struct {
	/*
		APIToken melindungi /v1/messages. Kosong berarti terbuka, cocok untuk
		load test di laptop, dan main menulis warning waktu boot.
		AdminToken kosong berarti semua /admin/* mati (404).
		MetricsToken kosong berarti /metrics terbuka; isinya tidak memuat teks pesan.
	*/
	APIToken     string
	AdminToken   string
	MetricsToken string

	// WebhookSecrets: nama provider ke shared secret. Provider yang tidak terdaftar dapat 404.
	WebhookSecrets   map[string][]byte
	WebhookTolerance time.Duration

	/*
		Shadow: hasil triage tetap disimpan dan bisa dibaca, tapi tidak ada
		callback yang dikirim ke helpdesk. Dipakai di masa evaluasi, waktu
		agent masih bekerja seperti biasa tanpa melihat hasil Triase.
	*/
	Shadow bool

	MaxBody         int64
	MaxMessageRunes int
	Limiter         *Limiter
}

type Server struct {
	cfg      Config
	svc      *pipeline.Service
	callback *hook.Dispatcher

	draining atomic.Bool

	rateLimited   atomic.Int64
	shadowSkipped atomic.Int64
	callbackErrs  atomic.Int64
	purged        atomic.Int64

	hookMu     sync.Mutex
	hookCounts map[[2]string]int64
}

// New membuat server. callback boleh nil kalau CALLBACK_URL tidak di-set.
func New(cfg Config, svc *pipeline.Service, callback *hook.Dispatcher) *Server {
	if cfg.MaxBody == 0 {
		cfg.MaxBody = 64 << 10
	}
	if cfg.MaxMessageRunes == 0 {
		cfg.MaxMessageRunes = 4000
	}
	if cfg.WebhookTolerance == 0 {
		cfg.WebhookTolerance = 5 * time.Minute
	}
	return &Server{cfg: cfg, svc: svc, callback: callback, hookCounts: map[[2]string]int64{}}
}

// SetDraining membuat /readyz menjawab 503 supaya load balancer berhenti mengirim request.
func (s *Server) SetDraining() { s.draining.Store(true) }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	api := func(h http.HandlerFunc) http.Handler { return s.limit(s.auth(s.cfg.APIToken, h)) }

	mux.Handle("POST /v1/messages", api(s.postMessage))
	mux.Handle("GET /v1/messages/{id}", api(s.getMessage))
	mux.HandleFunc("POST /v1/webhooks/{provider}", s.webhook)

	if s.cfg.AdminToken != "" {
		admin := func(h http.HandlerFunc) http.Handler { return s.auth(s.cfg.AdminToken, h) }
		mux.Handle("GET /admin/stats", admin(s.adminStats))
		mux.Handle("GET /admin/dump", admin(s.adminDump))
		mux.Handle("POST /admin/reset", admin(s.adminReset))
		mux.Handle("GET /admin/export", admin(s.adminExport))
	}

	mux.Handle("GET /metrics", s.auth(s.cfg.MetricsToken, s.metrics))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /readyz", s.readyz)
	return mux
}

/*
auth membandingkan bearer token secara constant-time. Keduanya di-hash
dulu supaya panjang token juga tidak bocor lewat waktu perbandingan.
Token kosong berarti endpoint tidak dijaga.
*/
func (s *Server) auth(token string, h http.HandlerFunc) http.Handler {
	if token == "" {
		return h
	}
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		sum := sha256.Sum256([]byte(got))
		if !ok || subtle.ConstantTimeCompare(want[:], sum[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="triase"`)
			writeError(w, http.StatusUnauthorized, "missing or invalid bearer token")
			return
		}
		h(w, r)
	})
}

func (s *Server) limit(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.cfg.Limiter.Allow(s.cfg.Limiter.ClientIP(r)) {
			s.rateLimited.Add(1)
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusTooManyRequests, "rate limit")
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) postMessage(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.cfg.MaxBody)).Decode(&in); err != nil || in.Text == "" {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, "body too large")
			return
		}
		writeError(w, http.StatusBadRequest, `body must be {"text": "..."}`)
		return
	}
	if utf8.RuneCountInString(in.Text) > s.cfg.MaxMessageRunes {
		writeError(w, http.StatusRequestEntityTooLarge, "message too long")
		return
	}
	t, err := s.svc.Submit(in.Text)
	switch {
	case errors.Is(err, pipeline.ErrQueueFull):
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusServiceUnavailable, t.View())
	case err != nil:
		slog.Error("submit failed", "err", err)
		writeError(w, http.StatusInternalServerError, "could not store message")
	default:
		writeJSON(w, http.StatusAccepted, t.View())
	}
}

func (s *Server) getMessage(w http.ResponseWriter, r *http.Request) {
	t, err := s.svc.Store.Get(r.PathValue("id"))
	if errors.Is(err, pipeline.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		slog.Error("store get failed", "err", err)
		writeError(w, http.StatusInternalServerError, "store error")
		return
	}
	writeJSON(w, http.StatusOK, t.View())
}

/*
Notify dipasang sebagai pipeline.Config.OnChange. Ia cuma menulis ke outbox,
pengirimannya dikerjakan Dispatcher di goroutine sendiri. Ticket yang masuk
lewat POST /v1/messages tidak punya provider, jadi tidak ada yang perlu
diberi tahu.
*/
func (s *Server) Notify(t *pipeline.Ticket, ev pipeline.Event) {
	if t.Provider == "" || s.callback == nil {
		return
	}
	if s.cfg.Shadow {
		s.shadowSkipped.Add(1)
		return
	}
	body, err := json.Marshal(CallbackBody{Event: ev, Ticket: t.View(), SentAt: time.Now().UTC()})
	if err == nil {
		err = s.callback.Enqueue(body)
	}
	if err != nil {
		s.callbackErrs.Add(1)
		slog.Error("callback enqueue failed", "ticket", t.ID, "err", err)
	}
}

// CallbackBody adalah isi POST ke CALLBACK_URL. Teks pesan tidak ikut dikirim balik.
type CallbackBody struct {
	Event  pipeline.Event      `json:"event"`
	Ticket pipeline.TicketView `json:"ticket"`
	SentAt time.Time           `json:"sent_at"`
}

/*
PurgeLoop menghapus ticket yang lebih tua dari retention, sekali di awal
lalu setiap every. retention 0 berarti tidak pernah menghapus.
*/
func (s *Server) PurgeLoop(ctx context.Context, retention, every time.Duration) {
	if retention <= 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		n, err := s.svc.Store.Purge(time.Now().Add(-retention))
		if err != nil {
			slog.Error("purge failed", "err", err)
		} else if n > 0 {
			s.purged.Add(int64(n))
			slog.Info("purged old tickets", "count", n, "retention", retention.String())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	body := map[string]any{
		"breaker": s.svc.Breaker.State().String(),
		"queue":   s.svc.QueueLen(),
		"shadow":  s.cfg.Shadow,
	}
	code := http.StatusOK
	if err := s.svc.Store.Ping(); err != nil {
		body["store"] = "error"
		code = http.StatusServiceUnavailable
	} else {
		body["store"] = "ok"
	}
	if s.draining.Load() {
		body["draining"] = true
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, body)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
