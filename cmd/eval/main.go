/*
eval runs the labeled dataset through one triager and scores it.

	go run ./cmd/eval -provider rules -data data/dev.jsonl
	go run ./cmd/eval -provider llm -url http://127.0.0.1:8081 -data data/dev.jsonl,data/test.jsonl \
	    -record data/cassette.jsonl -label gemma-schema

With -record, every model answer (including repair rounds) and how long it
took are written to a cassette that fakellm can replay later.
*/
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"triase/internal/cassette"
	"triase/internal/evalkit"
	"triase/internal/llm"
	"triase/internal/rules"
	"triase/internal/triage"
)

type row struct {
	ID        string         `json:"id"`
	Result    *triage.Result `json:"result"`
	Error     string         `json:"error,omitempty"`
	LatencyMs int64          `json:"latency_ms"`
	Meta      *llm.Meta      `json:"meta,omitempty"`
}

func main() {
	data := flag.String("data", "data/dev.jsonl", "comma-separated JSONL files")
	provider := flag.String("provider", "rules", "rules or llm")
	url := flag.String("url", "http://127.0.0.1:8081", "OpenAI-compatible base URL")
	model := flag.String("model", "gemma-3-4b-it", "model name sent to the server")
	schema := flag.Bool("schema", true, "send the JSON schema as response_format")
	repairs := flag.Int("repairs", 1, "repair rounds when the answer is unusable")
	conc := flag.Int("c", 1, "concurrent requests")
	timeout := flag.Duration("timeout", 3*time.Minute, "per-message timeout")
	label := flag.String("label", "", "name for the output file")
	record := flag.String("record", "", "write a cassette here")
	quiet := flag.Bool("q", false, "only print the summary line")
	merge := flag.Bool("merge", true, "keep only category and reply from the model (rules.Merge)")
	flag.Parse()

	items, err := evalkit.Load(strings.Split(*data, ",")...)
	if err != nil {
		log.Fatal(err)
	}
	client := &llm.Client{
		BaseURL: *url, Model: *model, UseSchema: *schema, MaxRepairs: *repairs, MaxTokens: 320,
		HTTP: &http.Client{},
	}

	rows := make([]row, len(items))
	var mu sync.Mutex
	var entries []cassette.Entry
	sem := make(chan struct{}, max(*conc, 1))
	var wg sync.WaitGroup
	start := time.Now()
	done := 0
	for i, it := range items {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			t0 := time.Now()
			rw := row{ID: it.ID}
			switch *provider {
			case "rules":
				r := rules.Triage(it.Text)
				rw.Result = &r
			case "llm":
				ctx, cancel := context.WithTimeout(context.Background(), *timeout)
				r, meta, err := client.Triage(ctx, it.Text)
				cancel()
				meta.Raw = ""
				rw.Meta = &meta
				if err != nil {
					rw.Error = err.Error()
				} else {
					if *merge {
						r = rules.Merge(it.Text, r)
					}
					rw.Result = &r
				}
				if *record != "" && len(meta.Raws) > 0 {
					mu.Lock()
					entries = append(entries, cassette.Entry{
						Key: cassette.Key(it.Text), PromptVersion: triage.PromptVersion(), Model: *model, Schema: *schema,
						Responses: meta.Raws, CallLatencies: meta.CallLatencies,
						PromptTokens: meta.PromptTokens, OutputTokens: meta.CompletionTokens,
					})
					mu.Unlock()
				}
			default:
				log.Fatalf("unknown provider %q", *provider)
			}
			rw.LatencyMs = time.Since(t0).Milliseconds()
			rows[i] = rw
			mu.Lock()
			done++
			if !*quiet && *provider == "llm" {
				status := "ok"
				if rw.Error != "" {
					status = "ERR " + rw.Error
				} else if rw.Meta.Repaired {
					status = "repaired"
				}
				fmt.Fprintf(os.Stderr, "[%d/%d] %s %dms %s\n", done, len(items), it.ID, rw.LatencyMs, status)
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	elapsed := time.Since(start)

	preds := make([]evalkit.Pred, len(rows))
	for i, r := range rows {
		preds[i] = evalkit.Pred{ID: r.ID, Result: r.Result}
	}
	rep := evalkit.Score(items, preds)

	name := *label
	if name == "" {
		name = *provider
	}
	ops := opsSummary(rows, elapsed)
	fmt.Println(rep.Markdown(fmt.Sprintf("%s on %s (prompt %s)", name, *data, triage.PromptVersion())))
	if *provider == "llm" {
		fmt.Println(ops.String())
	}

	os.MkdirAll("results", 0o755)
	out := filepath.Join("results", "eval-"+name+".json")
	f, err := os.Create(out)
	if err != nil {
		log.Fatal(err)
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	enc.Encode(map[string]any{
		"label": name, "provider": *provider, "model": *model, "schema": *schema, "data": *data,
		"prompt_version": triage.PromptVersion(), "concurrency": *conc, "merge": *merge, "at": time.Now().Format(time.RFC3339),
		"report": rep, "ops": ops, "rows": rows,
	})
	f.Close()
	fmt.Fprintf(os.Stderr, "wrote %s\n", out)

	if *record != "" {
		slices.SortFunc(entries, func(a, b cassette.Entry) int { return strings.Compare(a.Key, b.Key) })
		if err := cassette.Write(*record, entries); err != nil {
			log.Fatal(err)
		}
		fmt.Fprintf(os.Stderr, "recorded %d answers to %s\n", len(entries), *record)
	}
}

type ops struct {
	Messages     int     `json:"messages"`
	Seconds      float64 `json:"seconds"`
	PerSecond    float64 `json:"messages_per_second"`
	P50Ms        int64   `json:"p50_ms"`
	P90Ms        int64   `json:"p90_ms"`
	P99Ms        int64   `json:"p99_ms"`
	FirstInvalid int     `json:"first_answer_invalid"`
	Repaired     int     `json:"repaired"`
	Failed       int     `json:"failed"`
	DroppedIDs   int     `json:"hallucinated_ids_dropped"`
	OutputTokens int     `json:"completion_tokens"`
	TokensPerSec float64 `json:"completion_tokens_per_second"`
}

func opsSummary(rows []row, elapsed time.Duration) ops {
	o := ops{Messages: len(rows), Seconds: elapsed.Seconds()}
	o.PerSecond = float64(len(rows)) / max(elapsed.Seconds(), 1e-9)
	lat := make([]int64, 0, len(rows))
	for _, r := range rows {
		lat = append(lat, r.LatencyMs)
		if r.Error != "" {
			o.Failed++
		}
		if r.Meta == nil {
			continue
		}
		if r.Meta.FirstError != "" {
			o.FirstInvalid++
		}
		if r.Meta.Repaired {
			o.Repaired++
		}
		if r.Meta.DroppedID {
			o.DroppedIDs++
		}
		o.OutputTokens += r.Meta.CompletionTokens
	}
	slices.Sort(lat)
	q := func(p float64) int64 {
		if len(lat) == 0 {
			return 0
		}
		return lat[int(p*float64(len(lat)-1))]
	}
	o.P50Ms, o.P90Ms, o.P99Ms = q(0.5), q(0.9), q(0.99)
	o.TokensPerSec = float64(o.OutputTokens) / max(elapsed.Seconds(), 1e-9)
	return o
}

func (o ops) String() string {
	return fmt.Sprintf("| messages | msg/s | p50 | p90 | p99 | first answer invalid | repaired | failed | hallucinated IDs dropped | output tok/s |\n"+
		"|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n"+
		"| %d | %.2f | %.1f s | %.1f s | %.1f s | %d | %d | %d | %d | %.1f |\n",
		o.Messages, o.PerSecond, float64(o.P50Ms)/1000, float64(o.P90Ms)/1000, float64(o.P99Ms)/1000,
		o.FirstInvalid, o.Repaired, o.Failed, o.DroppedIDs, o.TokensPerSec)
}
