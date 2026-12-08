/*
Package privacy menyamarkan data pribadi sebelum teks keluar dari service
lewat jalur yang tidak perlu melihatnya: log dan file export.

Yang disamarkan: email, nomor HP, dan deretan angka panjang yang biasanya
nomor rekening, virtual account, kartu, atau NIK. Order ID (WT-XXXXXXXX)
sengaja dibiarkan, karena itu bukan data pribadi dan justru dibutuhkan
untuk evaluasi ulang.

Masking ini heuristik. Nama orang dan alamat tidak tertangkap, jadi log
tetap harus diperlakukan sebagai data internal. Tujuannya mengurangi
kebocoran yang paling sering, bukan menggantikan retention.
*/
package privacy

import (
	"context"
	"log/slog"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	emailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	// Deretan angka yang boleh dipisah spasi, titik, atau strip, opsional diawali +.
	numberRe = regexp.MustCompile(`\+?\d(?:[\d]|[ .\-]\d)*`)
	// Kata yang biasanya muncul tepat sebelum nomor rekening atau VA.
	accountHints = []string{"va", "virtual account", "rek", "rekening", "norek", "no rek", "account", "kartu", "card", "nik", "ktp", "ovo", "dana", "gopay", "wa", "whatsapp", "hp", "telp", "telepon"}
)

const (
	MaskEmail  = "[email]"
	MaskPhone  = "[telepon]"
	MaskNumber = "[nomor]"
)

func Mask(s string) string {
	s = emailRe.ReplaceAllString(s, MaskEmail)
	locs := numberRe.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	prev := 0
	for _, l := range locs {
		start, end := l[0], l[1]
		m := s[start:end]
		digits := countDigits(m)
		if partOfToken(s, start, end) || isOrderIDTail(s, start) {
			continue
		}
		var repl string
		switch {
		case looksLikePhone(m, digits):
			repl = MaskPhone
		case digits >= 10:
			repl = MaskNumber
		case digits >= 6 && hinted(s[:start]):
			repl = MaskNumber
		default:
			continue
		}
		b.WriteString(s[prev:start])
		b.WriteString(repl)
		prev = end
	}
	b.WriteString(s[prev:])
	return b.String()
}

func countDigits(s string) int {
	n := 0
	for _, r := range s {
		if r >= '0' && r <= '9' {
			n++
		}
	}
	return n
}

func looksLikePhone(m string, digits int) bool {
	c := strings.NewReplacer(" ", "", "-", "", ".", "").Replace(m)
	switch {
	case strings.HasPrefix(c, "+62"), strings.HasPrefix(c, "628"):
		return digits >= 10 && digits <= 15
	case strings.HasPrefix(c, "08"):
		return digits >= 10 && digits <= 13
	}
	return false
}

// partOfToken: angka yang menempel ke huruf (kode kursi A12, order WT7K2Q9M4X) bukan nomor.
func partOfToken(s string, start, end int) bool {
	before := lastRune(s[:start])
	after := firstRune(s[end:])
	return unicode.IsLetter(before) || unicode.IsLetter(after)
}

func isOrderIDTail(s string, start int) bool {
	p := strings.ToUpper(s[:start])
	return strings.HasSuffix(p, "WT-") || strings.HasSuffix(p, "WT ")
}

func hinted(before string) bool {
	tail := strings.ToLower(before)
	if len(tail) > 24 {
		tail = tail[len(tail)-24:]
	}
	tail = strings.TrimRight(tail, " :.#-")
	for _, h := range accountHints {
		if strings.HasSuffix(tail, h) || strings.HasSuffix(tail, h+" nya") || strings.HasSuffix(tail, h+"nya") {
			return true
		}
	}
	return false
}

func lastRune(s string) rune {
	r, _ := utf8.DecodeLastRuneInString(s)
	return r
}

func firstRune(s string) rune {
	r, _ := utf8.DecodeRuneInString(s)
	return r
}

/*
Handler membungkus slog.Handler lain dan menyamarkan message serta semua
attribute bertipe string atau error sebelum ditulis. Dengan begini kode
lain tidak perlu ingat memanggil Mask setiap kali log sesuatu.
*/
type Handler struct{ inner slog.Handler }

func NewHandler(inner slog.Handler) *Handler { return &Handler{inner: inner} }

func (h *Handler) Enabled(ctx context.Context, l slog.Level) bool { return h.inner.Enabled(ctx, l) }

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, Mask(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(maskAttr(a))
		return true
	})
	return h.inner.Handle(ctx, out)
}

func (h *Handler) WithAttrs(as []slog.Attr) slog.Handler {
	masked := make([]slog.Attr, len(as))
	for i, a := range as {
		masked[i] = maskAttr(a)
	}
	return &Handler{inner: h.inner.WithAttrs(masked)}
}

func (h *Handler) WithGroup(name string) slog.Handler {
	return &Handler{inner: h.inner.WithGroup(name)}
}

func maskAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, Mask(v.String()))
	case slog.KindGroup:
		g := v.Group()
		out := make([]any, len(g))
		for i, x := range g {
			out[i] = maskAttr(x)
		}
		return slog.Group(a.Key, out...)
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			return slog.String(a.Key, Mask(err.Error()))
		}
		if s, ok := v.Any().(interface{ String() string }); ok {
			return slog.String(a.Key, Mask(s.String()))
		}
	}
	return a
}
