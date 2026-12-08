package pipeline

import (
	"errors"
	"sync"
	"time"
)

var ErrNotFound = errors.New("ticket not found")

/*
Store adalah tempat ticket tinggal. Pipeline memegang *Ticket yang sedang
diproses di memory, dan setiap kali ada perubahan (versi baru, status akhir)
pipeline memanggil Save supaya storage ikut ter-update. Read endpoint
membaca dari Store, bukan dari memory pipeline.

Ada dua implementasi. MemStore di file ini dipakai untuk test dan load test,
karena angka benchmark di README diambil tanpa disk. Implementasi SQLite ada
di internal/store/sqlite dan dipakai waktu DB_PATH di-set.
*/
type Store interface {
	/*
		Create memberi ID ke t lalu menyimpannya. Kalau t punya Provider dan
		ExtID yang sudah pernah disimpan, t tidak disimpan dan ticket yang lama
		dikembalikan sebagai dup. Ini yang membuat webhook idempotent.
	*/
	Create(t *Ticket) (dup *Ticket, err error)
	// Save menulis status, versions, llm calls, dan error. Decision tidak ikut.
	Save(t *Ticket) error
	SaveDecision(id string, d Decision) error
	Get(id string) (*Ticket, error)
	GetByExt(provider, extID string) (*Ticket, error)
	// Pending dipakai waktu boot untuk mengantrekan ulang pekerjaan yang belum selesai.
	Pending() ([]*Ticket, error)
	CountPending() (int, error)
	// Each memanggil fn untuk setiap ticket, urut dari yang paling lama.
	Each(fn func(*Ticket) error) error
	// Purge menghapus ticket yang diterima sebelum cutoff.
	Purge(before time.Time) (int, error)
	Reset() error
	Ping() error
	Close() error
}

type MemStore struct {
	mu   sync.RWMutex
	m    map[string]*Ticket
	ext  map[string]*Ticket
	list []*Ticket
	seq  uint64
}

func NewMemStore() *MemStore {
	return &MemStore{m: map[string]*Ticket{}, ext: map[string]*Ticket{}}
}

func extKey(provider, extID string) string { return provider + "\x00" + extID }

func (s *MemStore) Create(t *Ticket) (*Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.ExtID != "" {
		if old, ok := s.ext[extKey(t.Provider, t.ExtID)]; ok {
			return old, nil
		}
	}
	s.seq++
	t.Assign(s.seq)
	s.m[t.ID] = t
	s.list = append(s.list, t)
	if t.ExtID != "" {
		s.ext[extKey(t.Provider, t.ExtID)] = t
	}
	return nil, nil
}

// Save kosong: MemStore menyimpan pointer yang sama dengan yang dipegang pipeline.
func (s *MemStore) Save(*Ticket) error { return nil }

func (s *MemStore) SaveDecision(id string, d Decision) error {
	t, err := s.Get(id)
	if err != nil {
		return err
	}
	t.SetDecision(d)
	return nil
}

func (s *MemStore) Get(id string) (*Ticket, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if t, ok := s.m[id]; ok {
		return t, nil
	}
	return nil, ErrNotFound
}

func (s *MemStore) GetByExt(provider, extID string) (*Ticket, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if t, ok := s.ext[extKey(provider, extID)]; ok {
		return t, nil
	}
	return nil, ErrNotFound
}

func (s *MemStore) snapshot() []*Ticket {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]*Ticket(nil), s.list...)
}

func (s *MemStore) Pending() ([]*Ticket, error) {
	var out []*Ticket
	for _, t := range s.snapshot() {
		if t.Status() == Pending {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *MemStore) CountPending() (int, error) {
	p, _ := s.Pending()
	return len(p), nil
}

func (s *MemStore) Each(fn func(*Ticket) error) error {
	for _, t := range s.snapshot() {
		if err := fn(t); err != nil {
			return err
		}
	}
	return nil
}

func (s *MemStore) Purge(before time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.list[:0]
	n := 0
	for _, t := range s.list {
		if t.Received.Before(before) {
			delete(s.m, t.ID)
			if t.ExtID != "" {
				delete(s.ext, extKey(t.Provider, t.ExtID))
			}
			n++
			continue
		}
		kept = append(kept, t)
	}
	clear(s.list[len(kept):])
	s.list = kept
	return n, nil
}

func (s *MemStore) Reset() error {
	s.mu.Lock()
	s.m = map[string]*Ticket{}
	s.ext = map[string]*Ticket{}
	s.list = nil
	s.mu.Unlock()
	return nil
}

func (s *MemStore) Ping() error  { return nil }
func (s *MemStore) Close() error { return nil }
