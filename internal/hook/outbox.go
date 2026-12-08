package hook

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type Item struct {
	ID       int64
	Body     []byte
	Attempts int
	NextAt   time.Time
	Created  time.Time
}

type Outbox interface {
	Push(body []byte) error
	// Due mengembalikan item yang NextAt-nya sudah lewat, paling lama dulu.
	Due(now time.Time, limit int) ([]Item, error)
	Ack(id int64) error
	Retry(id int64, attempts int, next time.Time) error
	Len() (int, error)
}

// MemOutbox dipakai kalau DB_PATH kosong, dan di test.
type MemOutbox struct {
	mu    sync.Mutex
	seq   int64
	items []Item
}

func (o *MemOutbox) Push(body []byte) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.seq++
	now := time.Now()
	o.items = append(o.items, Item{ID: o.seq, Body: body, NextAt: now, Created: now})
	return nil
}

func (o *MemOutbox) Due(now time.Time, limit int) ([]Item, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []Item
	for _, it := range o.items {
		if !it.NextAt.After(now) {
			out = append(out, it)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

func (o *MemOutbox) Ack(id int64) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i, it := range o.items {
		if it.ID == id {
			o.items = append(o.items[:i], o.items[i+1:]...)
			return nil
		}
	}
	return nil
}

func (o *MemOutbox) Retry(id int64, attempts int, next time.Time) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := range o.items {
		if o.items[i].ID == id {
			o.items[i].Attempts, o.items[i].NextAt = attempts, next
		}
	}
	return nil
}

func (o *MemOutbox) Len() (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.items), nil
}

/*
Dispatcher mengirim isi Outbox ke satu URL. Satu goroutine saja, karena
yang dituju biasanya helpdesk kecil dan urutan event per ticket (updated
lalu completed) lebih gampang dijaga kalau pengirimnya tunggal.

Response 2xx berarti selesai. 4xx selain 408 dan 429 berarti receiver
menolak isinya, jadi tidak di-retry. Sisanya di-retry dengan backoff
eksponensial sampai MaxAttempts, lalu dibuang dan dihitung di Dropped.
*/
type Dispatcher struct {
	URL         string
	Secret      []byte
	Outbox      Outbox
	Client      *http.Client
	MaxAttempts int
	BaseBackoff time.Duration
	MaxBackoff  time.Duration
	Now         func() time.Time

	Sent    atomic.Int64
	Failed  atomic.Int64
	Dropped atomic.Int64

	kick chan struct{}
	once sync.Once
}

func (d *Dispatcher) init() {
	d.once.Do(func() {
		d.kick = make(chan struct{}, 1)
		if d.Client == nil {
			d.Client = &http.Client{Timeout: 10 * time.Second}
		}
		if d.MaxAttempts == 0 {
			d.MaxAttempts = 8
		}
		if d.BaseBackoff == 0 {
			d.BaseBackoff = 2 * time.Second
		}
		if d.MaxBackoff == 0 {
			d.MaxBackoff = 5 * time.Minute
		}
		if d.Now == nil {
			d.Now = time.Now
		}
	})
}

// Enqueue menulis ke outbox lalu membangunkan Run tanpa menunggu.
func (d *Dispatcher) Enqueue(body []byte) error {
	d.init()
	if err := d.Outbox.Push(body); err != nil {
		return err
	}
	select {
	case d.kick <- struct{}{}:
	default:
	}
	return nil
}

// Run berjalan sampai ctx selesai. Item yang belum terkirim tetap di outbox.
func (d *Dispatcher) Run(ctx context.Context) {
	d.init()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		d.Flush(ctx)
		select {
		case <-ctx.Done():
			return
		case <-d.kick:
		case <-tick.C:
		}
	}
}

// Flush mengirim semua item yang sudah jatuh tempo. Dipisah dari Run supaya bisa dites.
func (d *Dispatcher) Flush(ctx context.Context) {
	d.init()
	for ctx.Err() == nil {
		items, err := d.Outbox.Due(d.Now(), 50)
		if err != nil {
			slog.Error("outbox read failed", "err", err)
			return
		}
		if len(items) == 0 {
			return
		}
		for _, it := range items {
			if ctx.Err() != nil {
				return
			}
			d.deliver(ctx, it)
		}
	}
}

func (d *Dispatcher) deliver(ctx context.Context, it Item) {
	err := d.post(ctx, it)
	if err == nil {
		d.Sent.Add(1)
		if err := d.Outbox.Ack(it.ID); err != nil {
			slog.Error("outbox ack failed", "id", it.ID, "err", err)
		}
		return
	}
	if ctx.Err() != nil {
		return
	}
	d.Failed.Add(1)
	attempts := it.Attempts + 1
	if permanent(err) || attempts >= d.MaxAttempts {
		d.Dropped.Add(1)
		slog.Warn("callback dropped", "delivery", it.ID, "attempts", attempts, "err", err)
		d.Outbox.Ack(it.ID)
		return
	}
	backoff := d.BaseBackoff << (attempts - 1)
	if backoff > d.MaxBackoff || backoff <= 0 {
		backoff = d.MaxBackoff
	}
	slog.Warn("callback failed, will retry", "delivery", it.ID, "attempts", attempts, "in", backoff, "err", err)
	if err := d.Outbox.Retry(it.ID, attempts, d.Now().Add(backoff)); err != nil {
		slog.Error("outbox retry failed", "id", it.ID, "err", err)
	}
}

type statusErr struct{ code int }

func (e statusErr) Error() string { return fmt.Sprintf("callback answered %d", e.code) }

func permanent(err error) bool {
	se, ok := err.(statusErr)
	return ok && se.code >= 400 && se.code < 500 && se.code != 408 && se.code != 429
}

func (d *Dispatcher) post(ctx context.Context, it Item) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL, bytes.NewReader(it.Body))
	if err != nil {
		return err
	}
	ts := d.Now().Unix()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
	req.Header.Set(HeaderSignature, Sign(d.Secret, ts, it.Body))
	req.Header.Set(HeaderDelivery, strconv.FormatInt(it.ID, 10))
	resp, err := d.Client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return statusErr{resp.StatusCode}
	}
	return nil
}
