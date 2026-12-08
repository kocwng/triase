package server

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

/*
Limiter adalah token bucket per IP. Ini bukan pertahanan DDoS (itu tugas
reverse proxy di depan), cuma pengaman supaya satu client yang salah
konfigurasi tidak memenuhi queue sendirian. Bucket yang lama tidak dipakai
dibuang sekali per menit supaya map-nya tidak tumbuh terus.
*/
type Limiter struct {
	Rate   float64 // token per detik, 0 berarti mati
	Burst  int
	Header string // misalnya X-Forwarded-For kalau ada reverse proxy di depan
	Now    func() time.Time

	mu        sync.Mutex
	buckets   map[string]*bucket
	lastSweep time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

func (l *Limiter) Allow(key string) bool {
	if l == nil || l.Rate <= 0 {
		return true
	}
	now := time.Now()
	if l.Now != nil {
		now = l.Now()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = map[string]*bucket{}
		l.lastSweep = now
	}
	if now.Sub(l.lastSweep) > time.Minute {
		for k, b := range l.buckets {
			if now.Sub(b.last) > time.Minute {
				delete(l.buckets, k)
			}
		}
		l.lastSweep = now
	}
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: float64(l.Burst), last: now}
		l.buckets[key] = b
	}
	b.tokens = min(float64(l.Burst), b.tokens+now.Sub(b.last).Seconds()*l.Rate)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

/*
ClientIP memakai Header hanya kalau di-set, karena header seperti
X-Forwarded-For bisa diisi sembarangan oleh client kalau tidak ada proxy
yang menimpanya. Yang diambil entri paling kiri, yaitu alamat yang ditulis
proxy pertama.
*/
func (l *Limiter) ClientIP(r *http.Request) string {
	if l != nil && l.Header != "" {
		if v := r.Header.Get(l.Header); v != "" {
			first, _, _ := strings.Cut(v, ",")
			return strings.TrimSpace(first)
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
