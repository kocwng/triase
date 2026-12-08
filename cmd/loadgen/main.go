/*
loadgen floods triase with messages from the labeled dataset at a fixed
rate, waits until every message is settled or past its SLA, then asks the
service for every ticket and scores what a CS agent would have seen at the
SLA moment. A triage that arrives after the SLA counts as no triage.

	go run ./cmd/loadgen -rate 20 -n 1200 -label twopass
	go run ./cmd/loadgen -rate 20 -n 1200 -chaos down:10s:15s -label twopass-down
*/
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"triase/internal/evalkit"
	"triase/internal/pipeline"
	"triase/internal/triage"
)

type sent struct {
	item   evalkit.Item
	id     string
	status int
}

func main() {
	target := flag.String("url", "http://127.0.0.1:8090", "triase base URL")
	llmURL := flag.String("llm", "http://127.0.0.1:8091", "fakellm base URL (for stats and chaos)")
	data := flag.String("data", "data/dev.jsonl,data/test.jsonl", "comma-separated JSONL files")
	n := flag.Int("n", 1200, "messages to send")
	rate := flag.Float64("rate", 20, "messages per second")
	seed := flag.Uint64("seed", 1, "shuffle seed")
	grace := flag.Duration("grace", 3*time.Second, "extra wait after the last SLA")
	chaos := flag.String("chaos", "", "mode:start:duration, e.g. down:10s:15s or slow:5s:20s")
	label := flag.String("label", "run", "name for the output file")
	outDir := flag.String("out", "results/load", "output directory")
	flag.StringVar(&adminToken, "token", os.Getenv("ADMIN_TOKEN"), "bearer token for /admin/* (default $ADMIN_TOKEN)")
	flag.Parse()

	items, err := evalkit.Load(strings.Split(*data, ",")...)
	if err != nil {
		log.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(*seed, 42))

	post(*target+"/admin/reset", nil)
	post(*llmURL+"/stats/reset", nil)
	post(*llmURL+"/chaos", map[string]string{"mode": "ok"})

	var cfg map[string]any
	getJSON(*target+"/admin/dump", &struct {
		Config *map[string]any `json:"config"`
	}{&cfg})
	slaMs, _ := cfg["sla_ms"].(float64)
	sla := time.Duration(slaMs) * time.Millisecond
	log.Printf("strategy=%v sla=%s rate=%.1f/s n=%d", cfg["strategy"], sla, *rate, *n)

	if *chaos != "" {
		go runChaos(*llmURL, *chaos)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	results := make([]sent, *n)
	var wg sync.WaitGroup
	start := time.Now()
	interval := time.Duration(float64(time.Second) / *rate)
	for i := range *n {
		if d := time.Until(start.Add(time.Duration(i) * interval)); d > 0 {
			time.Sleep(d)
		}
		it := items[rng.IntN(len(items))]
		wg.Go(func() {
			body, _ := json.Marshal(map[string]string{"text": it.Text})
			resp, err := client.Post(*target+"/v1/messages", "application/json", bytes.NewReader(body))
			s := sent{item: it}
			if err != nil {
				s.status = -1
			} else {
				var v pipeline.TicketView
				json.NewDecoder(resp.Body).Decode(&v)
				resp.Body.Close()
				s.status, s.id = resp.StatusCode, v.ID
			}
			results[i] = s
		})
	}
	wg.Wait()
	sendDur := time.Since(start)
	log.Printf("sent %d in %.1fs, waiting for SLA", *n, sendDur.Seconds())

	waitUntil := time.Now().Add(sla + *grace)
	for time.Now().Before(waitUntil) {
		var st struct {
			Pending int `json:"pending"`
		}
		getJSON(*target+"/admin/stats", &st)
		if st.Pending == 0 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	var dump struct {
		Stats   map[string]any        `json:"stats"`
		Tickets []pipeline.TicketView `json:"tickets"`
	}
	getJSON(*target+"/admin/dump", &dump)
	var llmStats map[string]any
	getJSON(*llmURL+"/stats", &llmStats)

	rep := score(results, dump.Tickets, sla, *rate)
	rep.Label = *label
	rep.Strategy = fmt.Sprint(cfg["strategy"])
	rep.Config = cfg
	rep.Rate, rep.N, rep.SendSeconds = *rate, *n, sendDur.Seconds()
	rep.Chaos = *chaos
	rep.Service = dump.Stats
	rep.LLMServer = llmStats

	os.MkdirAll(*outDir, 0o755)
	path := filepath.Join(*outDir, *label+".json")
	f, err := os.Create(path)
	if err != nil {
		log.Fatal(err)
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	enc.Encode(rep)
	f.Close()

	fmt.Println(header)
	fmt.Println(rep.Row())
	log.Printf("wrote %s", path)
}

const header = "| strategy | sent | rejected | triaged by SLA | by LLM | first triage p50 | p99 | category acc | urgent recall | urgent via LLM | LLM calls/msg | wasted LLM work |\n" +
	"|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|"

type Report struct {
	Label       string         `json:"label"`
	Strategy    string         `json:"strategy"`
	Config      map[string]any `json:"config"`
	Chaos       string         `json:"chaos,omitempty"`
	Rate        float64        `json:"rate"`
	N           int            `json:"n"`
	SendSeconds float64        `json:"send_seconds"`

	Rejected       int            `json:"rejected"`
	TriagedBySLA   float64        `json:"triaged_by_sla"`
	LLMBySLA       float64        `json:"llm_by_sla"`
	FirstP50Ms     float64        `json:"first_triage_p50_ms"`
	FirstP99Ms     float64        `json:"first_triage_p99_ms"`
	LLMP50Ms       float64        `json:"llm_triage_p50_ms"`
	UrgentN        int            `json:"urgent_n"`
	UrgentViaLLM   float64        `json:"urgent_llm_by_sla"`
	LLMCallsPerMsg float64        `json:"llm_calls_per_message"`
	LateLLM        int            `json:"llm_answers_after_sla"`
	Accuracy       evalkit.Report `json:"accuracy"`
	Service        map[string]any `json:"service"`
	LLMServer      map[string]any `json:"llm_server"`
	Timeline       []Bucket       `json:"timeline"`
}

// Bucket is one second of the run, for the replay chart.
type Bucket struct {
	Second  int `json:"t"`
	Arrived int `json:"arrived"`
	ByLLM   int `json:"by_llm"`
	ByRules int `json:"by_rules"`
	Nothing int `json:"nothing"`
}

func score(results []sent, tickets []pipeline.TicketView, sla time.Duration, rate float64) Report {
	byID := map[string]pipeline.TicketView{}
	for _, t := range tickets {
		byID[t.ID] = t
	}
	var rep Report
	var items []evalkit.Item
	var preds []evalkit.Pred
	var first, llmLat []float64
	triaged, viaLLM, urgentLLM, calls := 0, 0, 0, 0
	timeline := map[int]*Bucket{}

	for i, s := range results {
		key := fmt.Sprintf("load-%05d", i)
		it := s.item
		it.ID = key
		items = append(items, it)
		if s.status == http.StatusServiceUnavailable || s.status < 0 {
			rep.Rejected++
		}
		t, ok := byID[s.id]
		var visible *pipeline.Version
		if ok {
			calls += t.LLMCalls
			for j := range t.Versions {
				v := t.Versions[j]
				if j == 0 {
					first = append(first, float64(v.At.Milliseconds()))
				}
				if v.At <= sla {
					visible = &v
				} else if v.Source == pipeline.FromLLM {
					rep.LateLLM++
				}
			}
		}
		/*
			Detik di timeline diambil dari jadwal kirim (pesan ke-i dikirim di i/rate),
			bukan dari received_unix_ns. Jam dinding bisa lompat kalau Mac sleep,
			sedangkan jadwal kirim memakai monotonic clock.
		*/
		sec := int(float64(i) / rate)
		b := timeline[sec]
		if b == nil {
			b = &Bucket{Second: sec}
			timeline[sec] = b
		}
		b.Arrived++
		var res *triage.Result
		if visible != nil {
			r := visible.Result
			res = &r
			triaged++
			if visible.Source == pipeline.FromLLM {
				viaLLM++
				b.ByLLM++
				llmLat = append(llmLat, float64(visible.At.Milliseconds()))
				if it.Label.Urgency == triage.Tinggi {
					urgentLLM++
				}
			} else {
				b.ByRules++
			}
		} else {
			b.Nothing++
		}
		if it.Label.Urgency == triage.Tinggi {
			rep.UrgentN++
		}
		preds = append(preds, evalkit.Pred{ID: key, Result: res})
	}
	n := float64(max(len(results), 1))
	rep.TriagedBySLA = float64(triaged) / n
	rep.LLMBySLA = float64(viaLLM) / n
	rep.FirstP50Ms, rep.FirstP99Ms = quantile(first, 0.5), quantile(first, 0.99)
	rep.LLMP50Ms = quantile(llmLat, 0.5)
	if rep.UrgentN > 0 {
		rep.UrgentViaLLM = float64(urgentLLM) / float64(rep.UrgentN)
	}
	rep.LLMCallsPerMsg = float64(calls) / n
	rep.Accuracy = evalkit.Score(items, preds)
	rep.Accuracy.Misses = nil
	for _, b := range timeline {
		rep.Timeline = append(rep.Timeline, *b)
	}
	slices.SortFunc(rep.Timeline, func(a, b Bucket) int { return a.Second - b.Second })
	return rep
}

func (r Report) Row() string {
	wasted := "-"
	if c, ok := r.LLMServer["cancelled"].(float64); ok {
		if req, ok := r.LLMServer["requests"].(float64); ok && req > 0 {
			wasted = fmt.Sprintf("%.0f%%", 100*c/req)
		}
	}
	return fmt.Sprintf("| %s | %d | %d | %.1f%% | %.1f%% | %s | %s | %.1f%% | %.1f%% | %.1f%% | %.2f | %s |",
		r.Label, r.N, r.Rejected, 100*r.TriagedBySLA, 100*r.LLMBySLA, ms(r.FirstP50Ms), ms(r.FirstP99Ms),
		100*r.Accuracy.Category, 100*r.Accuracy.UrgentRecall, 100*r.UrgentViaLLM, r.LLMCallsPerMsg, wasted)
}

func ms(v float64) string {
	switch {
	case v < 0:
		return "-"
	case v < 1:
		return "<1 ms"
	case v < 1000:
		return fmt.Sprintf("%.0f ms", v)
	}
	return fmt.Sprintf("%.1f s", v/1000)
}

func quantile(xs []float64, q float64) float64 {
	if len(xs) == 0 {
		return -1
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	return s[int(q*float64(len(s)-1))]
}

func runChaos(llmURL, spec string) {
	parts := strings.Split(spec, ":")
	if len(parts) != 3 {
		log.Fatalf("chaos must be mode:start:duration, got %q", spec)
	}
	at, err1 := time.ParseDuration(parts[1])
	dur, err2 := time.ParseDuration(parts[2])
	if err1 != nil || err2 != nil {
		log.Fatalf("bad chaos durations in %q", spec)
	}
	time.Sleep(at)
	body := map[string]any{"mode": parts[0], "for": dur.String(), "factor": 3}
	post(llmURL+"/chaos", body)
	log.Printf("chaos %s on for %s", parts[0], dur)
}

// adminToken is sent on every helper call; fakellm ignores it.
var adminToken string

func do(method, url string, body io.Reader) *http.Response {
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		log.Fatalf("%s %s: %v", method, url, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if adminToken != "" {
		req.Header.Set("Authorization", "Bearer "+adminToken)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Fatalf("%s %s: %v", method, url, err)
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnauthorized {
		log.Fatalf("%s %s: %s (is ADMIN_TOKEN set for both triase and loadgen?)", method, url, resp.Status)
	}
	return resp
}

func post(url string, body any) {
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	do(http.MethodPost, url, &buf).Body.Close()
}

func getJSON(url string, v any) {
	resp := do(http.MethodGet, url, nil)
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		log.Fatalf("GET %s: %v", url, err)
	}
}
