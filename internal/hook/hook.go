/*
Package hook mengurus dua arah integrasi dengan helpdesk.

Masuk: helpdesk mengirim webhook yang ditandatangani HMAC-SHA256. Verify
memeriksa signature dan timestamp supaya request palsu dan replay lama
ditolak sebelum body-nya diproses.

Keluar: hasil triage dikirim balik ke CALLBACK_URL lewat outbox. Setiap
callback ditulis ke Outbox dulu, baru Dispatcher yang mengirimnya, dengan
retry dan backoff. Dengan SQLite store, outbox ikut tersimpan di disk, jadi
callback yang belum terkirim tidak hilang waktu service restart.

Skema signature-nya sama untuk dua arah:

	X-Triase-Timestamp: <unix detik>
	X-Triase-Signature: sha256=<hex HMAC-SHA256(secret, timestamp + "." + body)>
*/
package hook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

const (
	HeaderTimestamp = "X-Triase-Timestamp"
	HeaderSignature = "X-Triase-Signature"
	HeaderDelivery  = "X-Triase-Delivery"
)

var (
	ErrNoSignature  = errors.New("missing signature or timestamp")
	ErrBadTimestamp = errors.New("timestamp outside tolerance")
	ErrBadSignature = errors.New("signature mismatch")
)

func Sign(secret []byte, ts int64, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(strconv.FormatInt(ts, 10)))
	m.Write([]byte{'.'})
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

/*
Verify membandingkan signature secara constant-time. tolerance membatasi
selisih timestamp dengan jam server, supaya request yang pernah tersadap
tidak bisa diputar ulang berhari-hari kemudian. Idempotency di storage
tetap jadi lapisan kedua kalau replay terjadi di dalam tolerance.
*/
func Verify(secret []byte, tsHeader, sigHeader string, body []byte, now time.Time, tolerance time.Duration) error {
	if tsHeader == "" || sigHeader == "" {
		return ErrNoSignature
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(tsHeader), 10, 64)
	if err != nil {
		return ErrBadTimestamp
	}
	if d := now.Sub(time.Unix(ts, 0)); d > tolerance || d < -tolerance {
		return ErrBadTimestamp
	}
	want := Sign(secret, ts, body)
	if !hmac.Equal([]byte(want), []byte(strings.TrimSpace(sigHeader))) {
		return ErrBadSignature
	}
	return nil
}
