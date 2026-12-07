package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
	"unicode/utf8"

	"triase/internal/llm"
	"triase/internal/pipeline"
	"triase/internal/rules"
)

const maxMessageRunes = 4000

func main() {
	strategy, err := pipeline.ParseStrategy(env("STRATEGY", "twopass"))
	if err != nil {
		log.Fatal(err)
	}
	cfg := pipeline.Config{
		Strategy:         strategy,
		Workers:          envInt("WORKERS", 4),
		QueueSize:        envInt("QUEUE", 500),
		SLA:              envDur("SLA", 30*time.Second),
		CallTimeout:      envDur("CALL_TIMEOUT", 20*time.Second),
		Retries:          envInt("RETRIES", 2),
		BreakerThreshold: envInt("BREAKER_THRESHOLD", 5),
		BreakerCooldown:  envDur("BREAKER_COOLDOWN", 5*time.Second),
		LatencyPrior:     envDur("LATENCY_PRIOR", 0),
	}
	client := &llm.Client{
		BaseURL:    env("LLM_URL", "http://127.0.0.1:8091"),
		Model:      env("LLM_MODEL", "gemma-3-4b-it"),
		HTTP:       &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 256}},
		UseSchema:  env("LLM_SCHEMA", "true") == "true",
		MaxRepairs: envInt("LLM_REPAIRS", 1),
		MaxTokens:  envInt("LLM_MAX_TOKENS", 320),
	}
	if env("MERGE", "true") == "true" {
		cfg.Finalize = rules.Merge
	}
	svc := pipeline.New(cfg, client, rules.Triage)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil || in.Text == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must be {\"text\": \"...\"}"})
			return
		}
		if utf8.RuneCountInString(in.Text) > maxMessageRunes {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "message too long"})
			return
		}
		t, err := svc.Submit(in.Text)
		if errors.Is(err, pipeline.ErrQueueFull) {
			w.Header().Set("Retry-After", "5")
			writeJSON(w, http.StatusServiceUnavailable, t.View())
			return
		}
		writeJSON(w, http.StatusAccepted, t.View())
	})
	mux.HandleFunc("GET /v1/messages/{id}", func(w http.ResponseWriter, r *http.Request) {
		t, ok := svc.Store.Get(r.PathValue("id"))
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		writeJSON(w, http.StatusOK, t.View())
	})
	mux.HandleFunc("GET /admin/stats", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, stats(svc))
	})
	mux.HandleFunc("GET /admin/dump", func(w http.ResponseWriter, r *http.Request) {
		all := svc.Store.All()
		views := make([]pipeline.TicketView, len(all))
		for i, t := range all {
			views[i] = t.View()
		}
		writeJSON(w, http.StatusOK, map[string]any{"config": cfgView(svc.Config()), "stats": stats(svc), "tickets": views})
	})
	mux.HandleFunc("POST /admin/reset", func(w http.ResponseWriter, r *http.Request) {
		svc.Store.Reset()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })

	addr := env("ADDR", ":8090")
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Printf("triase listening on %s, strategy=%s workers=%d queue=%d sla=%s llm=%s schema=%v",
			addr, cfg.Strategy, cfg.Workers, cfg.QueueSize, cfg.SLA, client.BaseURL, client.UseSchema)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
	svc.Close()
}

func stats(s *pipeline.Service) map[string]any {
	pending := 0
	for _, t := range s.Store.All() {
		if t.View().Status == pipeline.Pending {
			pending++
		}
	}
	return map[string]any{
		"submitted":        s.C.Submitted.Load(),
		"rejected":         s.C.Rejected.Load(),
		"pending":          pending,
		"queue_len":        s.QueueLen(),
		"in_flight":        s.C.InFlight.Load(),
		"llm_ok":           s.C.LLMOK.Load(),
		"llm_fail":         s.C.LLMFail.Load(),
		"llm_http_calls":   s.C.LLMCalls.Load(),
		"to_rules":         s.C.ToRules.Load(),
		"overflow":         s.C.Overflow.Load(),
		"skipped_deadline": s.C.Expired.Load(),
		"breaker_rejected": s.C.BreakerRej.Load(),
		"breaker_state":    s.Breaker.State().String(),
		"breaker_trips":    s.Breaker.Trips(),
		"llm_p90_ms":       s.Window.Quantile(0.9).Milliseconds(),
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

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(env(k, "")); err == nil {
		return v
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(env(k, "")); err == nil {
		return v
	}
	return def
}
