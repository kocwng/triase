/*
Package evalkit loads the labeled dataset and scores predictions against it.
The eval command, the load generator, and the regression test all use the
same scoring, so "accuracy" means one thing everywhere in this repo.
*/
package evalkit

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"triase/internal/triage"
)

type Item struct {
	ID    string       `json:"id"`
	Text  string       `json:"text"`
	Label triage.Label `json:"label"`
	Tags  []string     `json:"tags"`
}

func Load(paths ...string) ([]Item, error) {
	var out []Item
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for line := 1; sc.Scan(); line++ {
			if strings.TrimSpace(sc.Text()) == "" {
				continue
			}
			var it Item
			if err := json.Unmarshal(sc.Bytes(), &it); err != nil {
				f.Close()
				return nil, fmt.Errorf("%s:%d: %w", p, line, err)
			}
			out = append(out, it)
		}
		f.Close()
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Pred is one prediction. Result is nil when the system produced nothing
// (rejected, failed, or too late), which always counts as wrong.
type Pred struct {
	ID     string
	Result *triage.Result
}

type Report struct {
	N            int                       `json:"n"`
	Answered     int                       `json:"answered"`
	Category     float64                   `json:"category_acc"`
	MacroF1      float64                   `json:"category_macro_f1"`
	Urgency      float64                   `json:"urgency_acc"`
	UrgentRecall float64                   `json:"urgent_recall"`
	UrgentN      int                       `json:"urgent_n"`
	OrderID      float64                   `json:"order_id_acc"`
	NeedsHuman   float64                   `json:"needs_human_acc"`
	HumanRecall  float64                   `json:"needs_human_recall"`
	AllFields    float64                   `json:"all_fields_acc"`
	ByTag        map[string]TagScore       `json:"by_tag"`
	PerCategory  map[triage.Category]F1    `json:"per_category"`
	Confusion    map[string]map[string]int `json:"confusion"`
	Misses       []Miss                    `json:"misses"`
}

type TagScore struct {
	N        int     `json:"n"`
	Category float64 `json:"category_acc"`
	All      float64 `json:"all_fields_acc"`
}

type F1 struct {
	Support   int     `json:"support"`
	Precision float64 `json:"precision"`
	Recall    float64 `json:"recall"`
	F1        float64 `json:"f1"`
}

type Miss struct {
	ID    string   `json:"id"`
	Field []string `json:"fields"`
	Want  string   `json:"want"`
	Got   string   `json:"got"`
}

func Score(items []Item, preds []Pred) Report {
	byID := map[string]*triage.Result{}
	for _, p := range preds {
		byID[p.ID] = p.Result
	}
	r := Report{N: len(items), ByTag: map[string]TagScore{}, PerCategory: map[triage.Category]F1{}, Confusion: map[string]map[string]int{}}
	var cat, urg, oid, hum, all, urgentHit, humanN, humanHit int
	tp, fp, fn := map[triage.Category]int{}, map[triage.Category]int{}, map[triage.Category]int{}
	tagN, tagCat, tagAll := map[string]int{}, map[string]int{}, map[string]int{}

	for _, it := range items {
		got := byID[it.ID]
		want := it.Label
		gotCat := "(none)"
		var wrong []string
		if got != nil {
			r.Answered++
			gotCat = string(got.Category)
		}
		if r.Confusion[string(want.Category)] == nil {
			r.Confusion[string(want.Category)] = map[string]int{}
		}
		r.Confusion[string(want.Category)][gotCat]++

		okCat := got != nil && got.Category == want.Category
		okUrg := got != nil && got.Urgency == want.Urgency
		okOID := got != nil && sameID(got.OrderID, want.OrderID)
		okHum := got != nil && got.NeedsHuman == want.NeedsHuman
		if okCat {
			cat++
			tp[want.Category]++
		} else {
			fn[want.Category]++
			if got != nil {
				fp[got.Category]++
			}
			wrong = append(wrong, "category")
		}
		if okUrg {
			urg++
		} else {
			wrong = append(wrong, "urgency")
		}
		if okOID {
			oid++
		} else {
			wrong = append(wrong, "order_id")
		}
		if okHum {
			hum++
		} else {
			wrong = append(wrong, "needs_human")
		}
		if want.Urgency == triage.Tinggi {
			r.UrgentN++
			if okUrg {
				urgentHit++
			}
		}
		if want.NeedsHuman {
			humanN++
			if got != nil && got.NeedsHuman {
				humanHit++
			}
		}
		allOK := okCat && okUrg && okOID && okHum
		if allOK {
			all++
		}
		for _, tag := range it.Tags {
			tagN[tag]++
			if okCat {
				tagCat[tag]++
			}
			if allOK {
				tagAll[tag]++
			}
		}
		if len(wrong) > 0 {
			r.Misses = append(r.Misses, Miss{ID: it.ID, Field: wrong, Want: labelString(want), Got: resultString(got)})
		}
	}

	n := float64(max(len(items), 1))
	r.Category = float64(cat) / n
	r.Urgency = float64(urg) / n
	r.OrderID = float64(oid) / n
	r.NeedsHuman = float64(hum) / n
	r.AllFields = float64(all) / n
	r.UrgentRecall = ratio(urgentHit, r.UrgentN)
	r.HumanRecall = ratio(humanHit, humanN)
	var f1sum float64
	for _, c := range triage.Categories {
		p := ratio(tp[c], tp[c]+fp[c])
		rc := ratio(tp[c], tp[c]+fn[c])
		f := 0.0
		if p+rc > 0 {
			f = 2 * p * rc / (p + rc)
		}
		r.PerCategory[c] = F1{Support: tp[c] + fn[c], Precision: p, Recall: rc, F1: f}
		f1sum += f
	}
	r.MacroF1 = f1sum / float64(len(triage.Categories))
	for tag, k := range tagN {
		r.ByTag[tag] = TagScore{N: k, Category: ratio(tagCat[tag], k), All: ratio(tagAll[tag], k)}
	}
	return r
}

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func sameID(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func idString(p *string) string {
	if p == nil {
		return "null"
	}
	return *p
}

func labelString(l triage.Label) string {
	return fmt.Sprintf("%s/%s/%s/human=%v", l.Category, l.Urgency, idString(l.OrderID), l.NeedsHuman)
}

func resultString(r *triage.Result) string {
	if r == nil {
		return "(no answer)"
	}
	return fmt.Sprintf("%s/%s/%s/human=%v", r.Category, r.Urgency, idString(r.OrderID), r.NeedsHuman)
}

func pct(f float64) string { return fmt.Sprintf("%.1f%%", f*100) }

// Markdown renders the headline numbers plus the per-tag slices.
func (r Report) Markdown(title string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### %s\n\n", title)
	fmt.Fprintf(&b, "| n | answered | category | macro-F1 | urgency | urgent recall | order_id | needs_human | human recall | all fields |\n")
	fmt.Fprintf(&b, "|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	fmt.Fprintf(&b, "| %d | %d | %s | %.3f | %s | %s | %s | %s | %s | %s |\n\n",
		r.N, r.Answered, pct(r.Category), r.MacroF1, pct(r.Urgency), pct(r.UrgentRecall), pct(r.OrderID),
		pct(r.NeedsHuman), pct(r.HumanRecall), pct(r.AllFields))

	tags := make([]string, 0, len(r.ByTag))
	for t := range r.ByTag {
		tags = append(tags, t)
	}
	sort.Strings(tags)
	fmt.Fprintf(&b, "| tag | n | category | all fields |\n|---|---:|---:|---:|\n")
	for _, t := range tags {
		s := r.ByTag[t]
		fmt.Fprintf(&b, "| %s | %d | %s | %s |\n", t, s.N, pct(s.Category), pct(s.All))
	}
	b.WriteString("\n")

	cols := make([]string, 0, len(triage.Categories)+1)
	for _, c := range triage.Categories {
		cols = append(cols, string(c))
	}
	cols = append(cols, "(none)")
	fmt.Fprintf(&b, "| gold \\ predicted | %s |\n|---|%s\n", strings.Join(short(cols), " | "), strings.Repeat("---:|", len(cols)))
	for _, c := range triage.Categories {
		row := r.Confusion[string(c)]
		cells := make([]string, len(cols))
		for i, col := range cols {
			if v := row[col]; v > 0 {
				cells[i] = fmt.Sprint(v)
			} else {
				cells[i] = "·"
			}
		}
		fmt.Fprintf(&b, "| %s | %s |\n", c, strings.Join(cells, " | "))
	}
	return b.String()
}

func short(cols []string) []string {
	out := slices.Clone(cols)
	for i, c := range out {
		out[i] = strings.ReplaceAll(c, "tiket_belum_masuk", "tiket_blm")
	}
	return out
}
