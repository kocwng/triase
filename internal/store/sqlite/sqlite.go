/*
Package sqlite menyimpan ticket dan outbox callback di satu file SQLite,
supaya service bisa restart tanpa kehilangan queue dan hasil triage.

Aku pilih SQLite karena target-nya toko kecil dengan satu instance: tidak
perlu menjalankan database server, backup cukup copy satu file, dan
throughput-nya jauh di atas yang dibutuhkan (model-nya sendiri cuma
sanggup beberapa pesan per detik). Driver-nya modernc.org/sqlite yang pure
Go, jadi binary tetap bisa di-build dengan CGO_ENABLED=0.

Semua akses lewat satu koneksi. Write di SQLite memang serial, dan dengan
satu koneksi tidak ada SQLITE_BUSY yang perlu di-retry. secure_delete
dinyalakan supaya isi pesan yang di-purge ditimpa nol, bukan cuma ditandai
kosong di file.
*/
package sqlite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"

	"triase/internal/hook"
	"triase/internal/pipeline"
)

const schema = `
CREATE TABLE IF NOT EXISTS tickets (
	seq         INTEGER PRIMARY KEY AUTOINCREMENT,
	provider    TEXT    NOT NULL DEFAULT '',
	ext_id      TEXT    NOT NULL DEFAULT '',
	text        TEXT    NOT NULL,
	received_ns INTEGER NOT NULL,
	deadline_ns INTEGER NOT NULL,
	prio        INTEGER NOT NULL DEFAULT 0,
	status      TEXT    NOT NULL,
	versions    TEXT    NOT NULL DEFAULT '[]',
	llm_calls   INTEGER NOT NULL DEFAULT 0,
	err         TEXT    NOT NULL DEFAULT '',
	decision    TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS tickets_ext ON tickets(provider, ext_id) WHERE ext_id != '';
CREATE INDEX IF NOT EXISTS tickets_status ON tickets(status);
CREATE INDEX IF NOT EXISTS tickets_received ON tickets(received_ns);

CREATE TABLE IF NOT EXISTS outbox (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	body       BLOB    NOT NULL,
	attempts   INTEGER NOT NULL DEFAULT 0,
	next_ns    INTEGER NOT NULL,
	created_ns INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS outbox_next ON outbox(next_ns);
`

type Store struct {
	db *sql.DB
}

var (
	_ pipeline.Store = (*Store)(nil)
	_ hook.Outbox    = (*Store)(nil)
)

// Open membuka atau membuat database. path ":memory:" dipakai di test.
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)" +
		"&_pragma=busy_timeout(5000)&_pragma=secure_delete(on)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetConnMaxLifetime(0)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqlite schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }
func (s *Store) Ping() error  { return s.db.Ping() }

func (s *Store) Create(t *pipeline.Ticket) (*pipeline.Ticket, error) {
	r := t.Record()
	if r.ExtID != "" {
		/*
			Cek dulu supaya pengiriman ulang tidak memakan nomor urut. Race antar
			pengiriman tetap ditangani ON CONFLICT di bawah.
		*/
		if dup, err := s.GetByExt(r.Provider, r.ExtID); err == nil {
			return dup, nil
		} else if !errors.Is(err, pipeline.ErrNotFound) {
			return nil, err
		}
	}
	vs, err := json.Marshal(nonNil(r.Versions))
	if err != nil {
		return nil, err
	}
	res, err := s.db.Exec(`INSERT INTO tickets (provider, ext_id, text, received_ns, deadline_ns, prio, status, versions)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		r.Provider, r.ExtID, r.Text, r.Received.UnixNano(), r.Deadline.UnixNano(), r.Prio, string(r.Status), string(vs))
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		dup, err := s.GetByExt(r.Provider, r.ExtID)
		if err != nil {
			return nil, fmt.Errorf("conflict but no existing row: %w", err)
		}
		return dup, nil
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	t.Assign(uint64(id))
	return nil, nil
}

func (s *Store) Save(t *pipeline.Ticket) error {
	r := t.Record()
	vs, err := json.Marshal(nonNil(r.Versions))
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE tickets SET prio = ?, status = ?, versions = ?, llm_calls = ?, err = ? WHERE seq = ?`,
		r.Prio, string(r.Status), string(vs), r.LLMCalls, r.Err, r.Seq)
	return err
}

func (s *Store) SaveDecision(id string, d pipeline.Decision) error {
	seq, ok := pipeline.SeqFromID(id)
	if !ok {
		return pipeline.ErrNotFound
	}
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	res, err := s.db.Exec(`UPDATE tickets SET decision = ? WHERE seq = ?`, string(b), seq)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return pipeline.ErrNotFound
	}
	return nil
}

const cols = `seq, provider, ext_id, text, received_ns, deadline_ns, prio, status, versions, llm_calls, err, decision`

type scanner interface{ Scan(...any) error }

func scan(row scanner) (*pipeline.Ticket, error) {
	var (
		r          pipeline.Record
		recv, dl   int64
		status, vs string
		decision   sql.NullString
	)
	if err := row.Scan(&r.Seq, &r.Provider, &r.ExtID, &r.Text, &recv, &dl, &r.Prio, &status, &vs, &r.LLMCalls, &r.Err, &decision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, pipeline.ErrNotFound
		}
		return nil, err
	}
	r.Received, r.Deadline, r.Status = time.Unix(0, recv), time.Unix(0, dl), pipeline.Status(status)
	if err := json.Unmarshal([]byte(vs), &r.Versions); err != nil {
		return nil, fmt.Errorf("ticket %d versions: %w", r.Seq, err)
	}
	if decision.Valid {
		r.Decision = new(pipeline.Decision)
		if err := json.Unmarshal([]byte(decision.String), r.Decision); err != nil {
			return nil, fmt.Errorf("ticket %d decision: %w", r.Seq, err)
		}
	}
	return pipeline.FromRecord(r), nil
}

func (s *Store) Get(id string) (*pipeline.Ticket, error) {
	seq, ok := pipeline.SeqFromID(id)
	if !ok {
		return nil, pipeline.ErrNotFound
	}
	return scan(s.db.QueryRow(`SELECT `+cols+` FROM tickets WHERE seq = ?`, seq))
}

func (s *Store) GetByExt(provider, extID string) (*pipeline.Ticket, error) {
	if extID == "" {
		return nil, pipeline.ErrNotFound
	}
	return scan(s.db.QueryRow(`SELECT `+cols+` FROM tickets WHERE provider = ? AND ext_id = ?`, provider, extID))
}

func (s *Store) query(q string, args ...any) ([]*pipeline.Ticket, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pipeline.Ticket
	for rows.Next() {
		t, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) Pending() ([]*pipeline.Ticket, error) {
	return s.query(`SELECT `+cols+` FROM tickets WHERE status = ? ORDER BY seq`, string(pipeline.Pending))
}

func (s *Store) CountPending() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM tickets WHERE status = ?`, string(pipeline.Pending)).Scan(&n)
	return n, err
}

/*
Each membaca per halaman 500 baris. Kalau rows dibiarkan terbuka selama fn
jalan (misalnya menulis response export ke client yang lambat), satu-satunya
koneksi tertahan dan pipeline tidak bisa menyimpan apa-apa.
*/
func (s *Store) Each(fn func(*pipeline.Ticket) error) error {
	var after uint64
	for {
		page, err := s.query(`SELECT `+cols+` FROM tickets WHERE seq > ? ORDER BY seq LIMIT 500`, after)
		if err != nil {
			return err
		}
		for _, t := range page {
			if err := fn(t); err != nil {
				return err
			}
		}
		if len(page) < 500 {
			return nil
		}
		after, _ = pipeline.SeqFromID(page[len(page)-1].ID)
	}
}

func (s *Store) Purge(before time.Time) (int, error) {
	res, err := s.db.Exec(`DELETE FROM tickets WHERE received_ns < ?`, before.UnixNano())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if _, err := s.db.Exec(`DELETE FROM outbox WHERE created_ns < ?`, before.UnixNano()); err != nil {
		return int(n), err
	}
	return int(n), nil
}

func (s *Store) Reset() error {
	_, err := s.db.Exec(`DELETE FROM tickets; DELETE FROM outbox;`)
	return err
}

func nonNil(v []pipeline.Version) []pipeline.Version {
	if v == nil {
		return []pipeline.Version{}
	}
	return v
}

func (s *Store) Push(body []byte) error {
	now := time.Now().UnixNano()
	_, err := s.db.Exec(`INSERT INTO outbox (body, next_ns, created_ns) VALUES (?, ?, ?)`, body, now, now)
	return err
}

func (s *Store) Due(now time.Time, limit int) ([]hook.Item, error) {
	rows, err := s.db.Query(`SELECT id, body, attempts, next_ns, created_ns FROM outbox WHERE next_ns <= ? ORDER BY id LIMIT ?`,
		now.UnixNano(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []hook.Item
	for rows.Next() {
		var it hook.Item
		var next, created int64
		if err := rows.Scan(&it.ID, &it.Body, &it.Attempts, &next, &created); err != nil {
			return nil, err
		}
		it.NextAt, it.Created = time.Unix(0, next), time.Unix(0, created)
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) Ack(id int64) error {
	_, err := s.db.Exec(`DELETE FROM outbox WHERE id = ?`, id)
	return err
}

func (s *Store) Retry(id int64, attempts int, next time.Time) error {
	_, err := s.db.Exec(`UPDATE outbox SET attempts = ?, next_ns = ? WHERE id = ?`, attempts, next.UnixNano(), id)
	return err
}

func (s *Store) Len() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM outbox`).Scan(&n)
	return n, err
}
