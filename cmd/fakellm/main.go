/*
fakellm pretends to be llama-server. It speaks the same
/v1/chat/completions API, has the same fixed number of slots, and queues
whatever does not fit in a slot. For each message it replays the answer the
real model gave during eval, after sleeping as long as the real call took.

	POST /chaos {"mode":"down","for":"20s"}    every call gets 503
	POST /chaos {"mode":"slow","factor":3}     latencies x3
	POST /chaos {"mode":"garbage"}             answers are not JSON
	POST /chaos {"mode":"ok"}                  back to normal
*/
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"triase/internal/cassette"
	"triase/internal/triage"
)

type server struct {
	entries map[string]cassette.Entry
	slots   chan struct{}
	speed   float64
	cancel  bool

	mu         sync.Mutex
	mode       string
	factor     float64
	until      time.Time
	requests   atomic.Int64
	served     atomic.Int64
	misses     atomic.Int64
	cancelled  atomic.Int64
	refused    atomic.Int64
	waiting    atomic.Int64
	maxWaiting atomic.Int64
	busy       atomic.Int64
}

func main() {
	addr := flag.String("addr", ":8091", "listen address")
	path := flag.String("cassette", "data/cassette.jsonl", "recorded answers from cmd/eval")
	slots := flag.Int("slots", 4, "parallel slots, like llama-server -np")
	speed := flag.Float64("speed", 1, "latency multiplier (0.5 = twice as fast as the recording)")
	cancel := flag.Bool("cancel", true, "free the slot when the client disconnects (llama-server does)")
	flag.Parse()

	entries, err := cassette.Load(*path)
	if err != nil {
		log.Fatal(err)
	}
	s := &server{entries: entries, slots: make(chan struct{}, *slots), speed: *speed, cancel: *cancel, mode: "ok", factor: 1}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.chat)
	mux.HandleFunc("POST /chaos", s.chaos)
	mux.HandleFunc("GET /stats", s.stats)
	mux.HandleFunc("POST /stats/reset", func(w http.ResponseWriter, r *http.Request) {
		for _, c := range []*atomic.Int64{&s.requests, &s.served, &s.misses, &s.cancelled, &s.refused, &s.maxWaiting} {
			c.Store(0)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"status":"ok"}`)) })
	log.Printf("fakellm on %s, %d answers, %d slots, speed x%.2f", *addr, len(entries), *slots, *speed)
	log.Fatal(http.ListenAndServe(*addr, mux))
}

func (s *server) currentMode() (string, float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.until.IsZero() && time.Now().After(s.until) {
		s.mode, s.factor, s.until = "ok", 1, time.Time{}
	}
	return s.mode, s.factor
}

func (s *server) chat(w http.ResponseWriter, r *http.Request) {
	s.requests.Add(1)
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) < 2 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	mode, factor := s.currentMode()
	if mode == "down" {
		s.refused.Add(1)
		http.Error(w, `{"error":"model unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	text, _ := triage.ExtractMessage(req.Messages[1].Content)
	round := 0
	for _, m := range req.Messages {
		if m.Role == "assistant" {
			round++
		}
	}
	e, ok := s.entries[cassette.Key(text)]
	content, latency := fallbackAnswer, 4*time.Second
	if ok && len(e.Responses) > 0 {
		i := min(round, len(e.Responses)-1)
		content = e.Responses[i]
		latency = e.CallLatencies[min(i, len(e.CallLatencies)-1)]
	} else {
		s.misses.Add(1)
	}
	if mode == "garbage" {
		content = "Maaf, saya tidak bisa membantu dengan itu."
	}
	latency = time.Duration(float64(latency) * s.speed * factor)

	n := s.waiting.Add(1)
	for {
		m := s.maxWaiting.Load()
		if n <= m || s.maxWaiting.CompareAndSwap(m, n) {
			break
		}
	}
	select {
	case s.slots <- struct{}{}:
		s.waiting.Add(-1)
	case <-r.Context().Done():
		s.waiting.Add(-1)
		s.cancelled.Add(1)
		return
	}
	s.busy.Add(1)
	defer func() { s.busy.Add(-1); <-s.slots }()

	t := time.NewTimer(latency)
	defer t.Stop()
	if s.cancel {
		select {
		case <-t.C:
		case <-r.Context().Done():
			s.cancelled.Add(1)
			return
		}
	} else {
		<-t.C
	}

	s.served.Add(1)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"object": "chat.completion",
		"model":  "fakellm-replay",
		"choices": []map[string]any{{
			"index":         0,
			"finish_reason": "stop",
			"message":       map[string]string{"role": "assistant", "content": content},
		}},
		"usage": map[string]int{"prompt_tokens": e.PromptTokens, "completion_tokens": e.OutputTokens},
	})
}

const fallbackAnswer = `{"category":"lainnya","urgency":"rendah","order_id":null,"needs_human":true,"reply":"Halo, pesanmu sudah kami terima."}`

func (s *server) chaos(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Mode   string  `json:"mode"`
		For    string  `json:"for"`
		Factor float64 `json:"factor"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	switch in.Mode {
	case "ok", "down", "slow", "garbage":
	default:
		http.Error(w, "mode must be ok, down, slow or garbage", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.mode, s.factor, s.until = in.Mode, 1, time.Time{}
	if in.Mode == "slow" {
		s.factor = max(in.Factor, 1)
	}
	if d, err := time.ParseDuration(in.For); err == nil {
		s.until = time.Now().Add(d)
	}
	s.mu.Unlock()
	log.Printf("chaos: %s for %q", in.Mode, in.For)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) stats(w http.ResponseWriter, r *http.Request) {
	mode, _ := s.currentMode()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"mode":        mode,
		"requests":    s.requests.Load(),
		"served":      s.served.Load(),
		"misses":      s.misses.Load(),
		"cancelled":   s.cancelled.Load(),
		"refused":     s.refused.Load(),
		"waiting":     s.waiting.Load(),
		"max_waiting": s.maxWaiting.Load(),
		"busy":        s.busy.Load(),
	})
}
