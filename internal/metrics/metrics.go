/*
Package metrics menulis format text exposition Prometheus pakai standard
library saja. Isinya sengaja kecil: Encoder untuk menulis sample, dan
Histogram untuk latency. Tidak ada registry global, handler /metrics yang
memutuskan apa saja yang ditulis setiap kali di-scrape.

Aturan yang dijaga di sini: label value cuma boleh berasal dari himpunan
yang terbatas (nama strategi, source, nama provider yang terdaftar). Isi
pesan pelanggan tidak pernah masuk ke metrics.
*/
package metrics

import (
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Encoder struct {
	w   io.Writer
	err error
}

func NewEncoder(w io.Writer) *Encoder { return &Encoder{w: w} }

func (e *Encoder) Err() error { return e.err }

func (e *Encoder) printf(format string, a ...any) {
	if e.err != nil {
		return
	}
	_, e.err = fmt.Fprintf(e.w, format, a...)
}

// Header menulis baris HELP dan TYPE. Panggil sekali per metric family.
func (e *Encoder) Header(name, typ, help string) {
	e.printf("# HELP %s %s\n# TYPE %s %s\n", name, escapeHelp(help), name, typ)
}

// Sample menulis satu nilai. labels berpasangan: nama, nilai, nama, nilai.
func (e *Encoder) Sample(name string, v float64, labels ...string) {
	e.printf("%s%s %s\n", name, formatLabels(labels), formatFloat(v))
}

// One menulis family yang isinya cuma satu sample tanpa label.
func (e *Encoder) One(name, typ, help string, v float64) {
	e.Header(name, typ, help)
	e.Sample(name, v)
}

func formatLabels(kv []string) string {
	if len(kv) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i+1 < len(kv); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(kv[i])
		b.WriteString(`="`)
		b.WriteString(escapeLabel(kv[i+1]))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
var helpEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`)

func escapeLabel(s string) string { return labelEscaper.Replace(s) }
func escapeHelp(s string) string  { return helpEscaper.Replace(s) }

func formatFloat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

/*
Histogram menyimpan jumlah observasi per bucket (kumulatif waktu ditulis),
sum, dan count. Bucket-nya dalam detik.
*/
type Histogram struct {
	bounds []float64

	mu     sync.Mutex
	counts []uint64
	sum    float64
	count  uint64
}

func NewHistogram(bounds ...float64) *Histogram {
	return &Histogram{bounds: bounds, counts: make([]uint64, len(bounds))}
}

func (h *Histogram) Observe(v float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, b := range h.bounds {
		if v <= b {
			h.counts[i]++
			break
		}
	}
	h.sum += v
	h.count++
}

func (h *Histogram) ObserveDuration(d time.Duration) { h.Observe(d.Seconds()) }

// Write menulis family lengkap: HELP, TYPE, bucket kumulatif, sum, count.
func (h *Histogram) Write(e *Encoder, name, help string) {
	h.mu.Lock()
	counts := append([]uint64(nil), h.counts...)
	sum, count := h.sum, h.count
	h.mu.Unlock()

	e.Header(name, "histogram", help)
	var cum uint64
	for i, b := range h.bounds {
		cum += counts[i]
		e.Sample(name+"_bucket", float64(cum), "le", formatFloat(b))
	}
	e.Sample(name+"_bucket", float64(count), "le", "+Inf")
	e.Sample(name+"_sum", sum)
	e.Sample(name+"_count", float64(count))
}

// Count dan Sum dipakai test dan endpoint stats.
func (h *Histogram) Count() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.count
}
