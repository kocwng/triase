package privacy

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestMask(t *testing.T) {
	cases := []struct{ in, want string }{
		{"email aku dina.p@gmail.com ya", "email aku [email] ya"},
		{"wa 0812-3456-7890 min", "wa [telepon] min"},
		{"hubungi +62 812 3456 7890", "hubungi [telepon]"},
		{"nomor VA 8808 1234 belum masuk", "nomor VA [nomor] belum masuk"},
		{"VA: 880812345678901 udah ditransfer", "VA: [nomor] udah ditransfer"},
		{"rek bca 1234567890 a.n. dina", "rek bca [nomor] a.n. dina"},
		{"kartu 4111 1111 1111 1111", "kartu [nomor]"},
		// Yang bukan data pribadi harus tetap utuh.
		{"order WT-88081234 belum masuk", "order WT-88081234 belum masuk"},
		{"order wt88081234", "order wt88081234"},
		{"WT-7K2Q9M4X kursi A12", "WT-7K2Q9M4X kursi A12"},
		{"kepotong 2x, total 1.500.000", "kepotong 2x, total 1.500.000"},
		{"gate buka 16.30 tanggal 12", "gate buka 16.30 tanggal 12"},
		{"kode 123456 dari mana", "kode 123456 dari mana"},
	}
	for _, c := range cases {
		if got := Mask(c.in); got != c.want {
			t.Errorf("Mask(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

func TestHandlerMasksEverything(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(NewHandler(slog.NewTextHandler(&buf, nil))).With("from", "dina@example.com")
	log.Info("pesan dari 081234567890", "text", "VA 1234567890123", "err", errors.New("gagal kirim ke a@b.co"),
		slog.Group("g", "x", "0812 9999 8888"), "n", 7)
	out := buf.String()
	for _, leak := range []string{"dina@example.com", "081234567890", "1234567890123", "a@b.co", "0812 9999 8888"} {
		if strings.Contains(out, leak) {
			t.Errorf("log leaked %q:\n%s", leak, out)
		}
	}
	if !strings.Contains(out, "n=7") {
		t.Errorf("non-string attrs must pass through: %s", out)
	}
}
