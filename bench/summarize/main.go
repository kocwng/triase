// summarize turns a folder of loadgen reports into one median table.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type report struct {
	Strategy       string  `json:"strategy"`
	N              int     `json:"n"`
	Rejected       int     `json:"rejected"`
	TriagedBySLA   float64 `json:"triaged_by_sla"`
	LLMBySLA       float64 `json:"llm_by_sla"`
	FirstP50Ms     float64 `json:"first_triage_p50_ms"`
	FirstP99Ms     float64 `json:"first_triage_p99_ms"`
	UrgentViaLLM   float64 `json:"urgent_llm_by_sla"`
	LLMCallsPerMsg float64 `json:"llm_calls_per_message"`
	Accuracy       struct {
		Category     float64 `json:"category_acc"`
		UrgentRecall float64 `json:"urgent_recall"`
		HumanRecall  float64 `json:"needs_human_recall"`
	} `json:"accuracy"`
	LLMServer map[string]any `json:"llm_server"`
}

var order = []string{"direct", "queue", "degrade", "twopass"}

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: summarize <dir>")
	}
	files, _ := filepath.Glob(filepath.Join(os.Args[1], "*.json"))
	by := map[string][]report{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			log.Fatal(err)
		}
		var r report
		if err := json.Unmarshal(b, &r); err != nil {
			log.Fatalf("%s: %v", f, err)
		}
		by[r.Strategy] = append(by[r.Strategy], r)
	}
	fmt.Printf("Median of %s runs per strategy, range in brackets. Folder: `%s`\n\n", runsLabel(by), os.Args[1])
	fmt.Println("| strategy | rejected | triaged by SLA | by LLM | first triage p50 | first triage p99 | category acc | urgent recall | urgent via LLM | needs_human recall | LLM calls/msg | wasted LLM work |")
	fmt.Println("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|")
	for _, s := range order {
		rs := by[s]
		if len(rs) == 0 {
			continue
		}
		col := func(f func(report) float64, format func(float64) string) string {
			v := make([]float64, len(rs))
			for i, r := range rs {
				v[i] = f(r)
			}
			slices.Sort(v)
			med := v[len(v)/2]
			if len(v) == 1 || format(v[0]) == format(v[len(v)-1]) {
				return format(med)
			}
			return fmt.Sprintf("%s (%s–%s)", format(med), format(v[0]), format(v[len(v)-1]))
		}
		fmt.Printf("| `%s` | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", s,
			col(func(r report) float64 { return float64(r.Rejected) / float64(r.N) }, pct),
			col(func(r report) float64 { return r.TriagedBySLA }, pct),
			col(func(r report) float64 { return r.LLMBySLA }, pct),
			col(func(r report) float64 { return r.FirstP50Ms }, ms),
			col(func(r report) float64 { return r.FirstP99Ms }, ms),
			col(func(r report) float64 { return r.Accuracy.Category }, pct),
			col(func(r report) float64 { return r.Accuracy.UrgentRecall }, pct),
			col(func(r report) float64 { return r.UrgentViaLLM }, pct),
			col(func(r report) float64 { return r.Accuracy.HumanRecall }, pct),
			col(func(r report) float64 { return r.LLMCallsPerMsg }, func(f float64) string { return fmt.Sprintf("%.2f", f) }),
			col(func(r report) float64 {
				req, _ := r.LLMServer["requests"].(float64)
				canc, _ := r.LLMServer["cancelled"].(float64)
				if req == 0 {
					return 0
				}
				return canc / req
			}, pct),
		)
	}
}

func runsLabel(by map[string][]report) string {
	var ns []string
	for _, s := range order {
		if len(by[s]) > 0 {
			ns = append(ns, fmt.Sprint(len(by[s])))
		}
	}
	slices.Sort(ns)
	ns = slices.Compact(ns)
	return strings.Join(ns, "/")
}

func pct(f float64) string { return fmt.Sprintf("%.1f%%", f*100) }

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
