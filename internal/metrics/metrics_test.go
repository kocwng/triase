package metrics

import (
	"strings"
	"testing"
	"time"
)

func TestHistogramIsCumulative(t *testing.T) {
	h := NewHistogram(1, 5, 10)
	h.ObserveDuration(500 * time.Millisecond)
	h.Observe(3)
	h.Observe(3)
	h.Observe(60)
	var b strings.Builder
	e := NewEncoder(&b)
	h.Write(e, "x_seconds", "latency")
	want := []string{
		`x_seconds_bucket{le="1"} 1`,
		`x_seconds_bucket{le="5"} 3`,
		`x_seconds_bucket{le="10"} 3`,
		`x_seconds_bucket{le="+Inf"} 4`,
		`x_seconds_sum 66.5`,
		`x_seconds_count 4`,
		"# TYPE x_seconds histogram",
	}
	for _, w := range want {
		if !strings.Contains(b.String(), w+"\n") {
			t.Errorf("missing %q in\n%s", w, b.String())
		}
	}
}

func TestLabelEscaping(t *testing.T) {
	var b strings.Builder
	NewEncoder(&b).Sample("m", 1, "a", "x\"y\\z\n")
	if got := b.String(); got != "m{a=\"x\\\"y\\\\z\\n\"} 1\n" {
		t.Fatalf("got %q", got)
	}
}
