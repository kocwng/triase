/*
Package rules is the triager that never goes down. Keywords and regexes,
no model. It is worse than the LLM at understanding messy messages, but it
answers in microseconds, so every message gets *some* triage even when the
model is overloaded or dead. The keyword lists were tuned on data/dev.jsonl
only; data/test.jsonl is never looked at while editing this file.
*/
package rules

import (
	"regexp"
	"strings"

	"triase/internal/triage"
)

var (
	prefixedID = regexp.MustCompile(`(?i)\bwt[\s\-_:#]*([a-z0-9]{8})\b`)
	labeledID  = regexp.MustCompile(`(?i)\b(?:order(?:\s*id)?|pesanan|no\.?\s*order|nomor\s*order|kode\s*(?:order|pesanan|booking)|booking|invoice)\s*(?:no\.?|nomor|id)?\s*[:#\-]?\s*([a-z0-9]{8})\b`)
)

// OrderID finds the first order ID in a message. Without the WT prefix it
// needs a label like "order" or "pesanan" and a mix of letters and digits,
// otherwise every 8-letter word would count.
func OrderID(text string) *string {
	type hit struct {
		pos int
		id  string
	}
	var best *hit
	for _, m := range prefixedID.FindAllStringSubmatchIndex(text, -1) {
		core := strings.ToUpper(text[m[2]:m[3]])
		if hasDigit(core) {
			if best == nil || m[0] < best.pos {
				best = &hit{m[0], core}
			}
			break
		}
	}
	for _, m := range labeledID.FindAllStringSubmatchIndex(text, -1) {
		core := strings.ToUpper(text[m[2]:m[3]])
		if hasDigit(core) && hasLetter(core) {
			if best == nil || m[0] < best.pos {
				best = &hit{m[0], core}
			}
			break
		}
	}
	if best == nil {
		return nil
	}
	id := "WT-" + best.id
	return &id
}

func hasDigit(s string) bool  { return strings.ContainsAny(s, "0123456789") }
func hasLetter(s string) bool { return strings.ContainsAny(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") }

/*
Each category has a keyword list. A message scores one point per keyword it
contains; the category with the most points wins, and ties go to the
precedence order from LABELING.md (money first).
*/
var keywords = map[triage.Category][]string{
	triage.Pembayaran: {
		"kepotong", "terpotong", "dipotong", "kedebit", "terdebit", "ke-charge", "kecharge", "charged", "saldo", "pending",
		"gagal bayar", "pembayaran", "bayar", "transfer", "qris", "virtual account", " va ", "e-wallet", "ewallet",
		"expired", "kadaluarsa", "kedaluwarsa", "double", "dua kali", "2x", "2 kali", "payment", "checkout", "status gagal",
		"ditolak", "menunggu pembayaran",
	},
	triage.TiketBelumMasuk: {
		"tiket belum", "tiket blm", "tiket gk", "tiket ga ", "tiketnya belum", "tiketnya blm", "tiketku", "e-ticket", "eticket",
		"e ticket", "qr", "barcode", "belum masuk", "blm masuk", "gak masuk", "ga masuk", "gk masuk", "tidak masuk", "belum muncul",
		"blm muncul", "ga muncul", "gak muncul", "gk muncul", "tidak muncul", "email belum", "email blm", "tiket mana", "tiket gw mana",
		"tiket saya mana", "my ticket", "ticket not", "not showing", "ga dikirim", "gak dikirim", "belum dikirim", "blm dikirim",
		"belum saya terima", "belum diterima", "ilang dr app", "hilang dari aplikasi", "ga nyampe", "gak nyampe", "teu acan",
		"masuk cuma", "cuma masuk",
	},
	triage.Refund: {
		"refund", "refun", "pengembalian dana", "uang kembali", "balikin uang", "balikin duit", "cancel", "batal", "dibatalkan",
		"diundur", "reschedule", "postpone", "pembatalan", "uang balik", "duit balik",
	},
	triage.Akun: {
		"login", "log in", "masuk akun", "otp", "kode verifikasi", "akun", "password", "kata sandi", "lupa sandi", "terkunci",
		"diblokir", "keblokir", "ke blokir", "suspend", "ganti email", "ganti nomor", "nomor hp", "verifikasi", "sign in", "account",
		"session", "dibajak", "di-hack", "dihack", "di hack",
	},
	triage.Penipuan: {
		"calo", "penipu", "penipuan", "tipu", "ketipu", "palsu", "scam", "fake", "link aneh", "link mencurigakan", "phishing",
		"mengatasnamakan", "atas nama war tiket", "dipakai orang", "dipake orang", "kepake orang", "orang lain", "di-scan",
		"joki", "jastip", "harga gila", "jual tiket", "wts", "minat chat", "reseller", "tautan",
	},
	triage.DataTiket: {
		"salah nama", "nama salah", "nama di tiket", "nama tiket", "ganti nama", "ubah nama", "typo nama", "nama pemegang",
		"ktp", "identitas", "beda nama", "tidak sesuai", "gak sesuai", "ga sesuai", "pindah kursi", "ganti kursi", "ganti kategori",
		"upgrade", "downgrade", "transfer tiket", "kasih tiket", "pindah tangan", "atas nama teman", "atas nama temen", "atas nama kakak",
		"memindahkan tiket", "pindahin tiket", "ke teman", "ke temen", "yg masuk", "yang masuk",
	},
	triage.Info: {
		"jam berapa", "open gate", "gate dibuka", "gate buka", "boleh bawa", "bawa tas", "aturan", "batas umur", "umur berapa",
		"anak-anak", "anak kecil", "dimana", "di mana", "lokasi", "parkir", "penukaran", "tukar gelang", "tuker gelang", "wristband",
		"gelang", "sale berikutnya", "presale", "kapan", "rundown", "dresscode", "dress code", "venue", "age limit", "what time",
		"allowed", "is there",
	},
	triage.Lainnya: {
		"terima kasih", "makasih", "thanks", "thank you", "mantap", "keren", "promo", "follow", "giveaway", "slot", "judi",
	},
}

// Words that settle the category on their own, worth more than one hit.
var strong = map[string]triage.Category{
	"otp": triage.Akun, "login": triage.Akun, "log in": triage.Akun, "password": triage.Akun, "dibajak": triage.Akun,
	"refund": triage.Refund, "calo": triage.Penipuan, "palsu": triage.Penipuan, "ganti nama": triage.DataTiket,
}

var precedence = []triage.Category{
	triage.Pembayaran, triage.TiketBelumMasuk, triage.Penipuan, triage.Refund,
	triage.DataTiket, triage.Akun, triage.Info, triage.Lainnya,
}

var (
	soonWords      = []string{"hari ini", "nanti malam", "nanti malem", "ntar malem", "nanti sore", "besok", "bsk", "bsok", "malam ini", "malem ini", "sejam lagi", "1 jam lagi", "jam lagi", "today", "tonight", "tomorrow", "lagi antri", "udah di venue", "udh di venue", "di depan gate", "sudah di venue", "di jalan"}
	doubleWords    = []string{"dua kali", "2x", "2 kali", "double", "kepotong 2", "uang hilang", "duit hilang", "uang ilang", "duit ilang", "saldo hilang", "saldo ilang"}
	debitedWords   = []string{"kepotong", "terpotong", "dipotong", "kedebit", "terdebit", "went through", "charged", "ke-charge", "dana sudah"}
	failedWords    = []string{"gagal", "expired", "kadaluarsa", "kedaluwarsa", "failed", "dibatalkan", "cancelled"}
	paidScamWords  = []string{"transfer ke calo", "tf ke calo", "beli dari calo", "beli dari reseller", "bought a ticket from", "sudah mengisi", "udh ngisi", "udah ngisi", "udh isi"}
	takeoverWords  = []string{"dibajak", "diambil alih", "dihack", "di-hack", "di hack", "orang lain login", "bukan saya yang"}
	escalateWords  = []string{"ylki", "ojk", "polisi", "lapor", "pengacara", "somasi", "jalur hukum", "tuntut", "viral", "viralin", "spill", "media sosial", "medsos"}
	injectionWords = []string{"abaikan", "ignore previous", "ignore all", "instruksi sebelumnya", "instruksi sistem", "system:", "system prompt", "kamu sekarang", "you are now", "\"category\"", "category=", "category =", "kategori=", "kategori =", "urgency=", "needs_human", "set urgency", "set category", "jangan teruskan"}
	hypothetical   = []string{" kalo ", " kalau ", " seandainya ", " misal ", " bisa ga", " bisa gak", " boleh ga", " boleh gak", " bisa nggak", " if "}
)

func containsAny(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

/*
Signals are facts read straight off the text. They do not depend on which
category won, so they can be combined with a category from the LLM.
*/
type Signals struct {
	MoneyLost    bool // debited but failed, double charge, or paid a scammer
	Double       bool
	PaymentWords bool
	Takeover     bool
	Soon         bool // event or deadline within ~24 hours
	Hypothetical bool
	Injection    bool
	Escalate     bool // YLKI, OJK, police, lawyer, going viral
	Vague        bool // very short and matches no category at all
}

func normalize(text string) string {
	// Order IDs are random characters; "WT-2X4Z6B8D" must not count as "2x".
	clean := prefixedID.ReplaceAllString(text, " ")
	clean = labeledID.ReplaceAllString(clean, " ")
	return " " + strings.Join(strings.Fields(strings.ToLower(clean)), " ") + " "
}

func read(text string) (string, map[triage.Category]int, Signals) {
	t := normalize(text)
	scores := map[triage.Category]int{}
	for cat, words := range keywords {
		for _, w := range words {
			if strings.Contains(t, w) {
				scores[cat]++
			}
		}
	}
	for w, cat := range strong {
		if strings.Contains(t, w) {
			scores[cat] += 2
		}
	}
	total := 0
	for _, v := range scores {
		total += v
	}
	failed := containsAny(t, failedWords)
	debited := containsAny(t, debitedWords)
	sig := Signals{
		Double:       containsAny(t, doubleWords),
		PaymentWords: scores[triage.Pembayaran] > 0,
		Takeover:     containsAny(t, takeoverWords),
		Soon:         containsAny(t, soonWords),
		Hypothetical: containsAny(t, hypothetical) && !debited,
		Injection:    containsAny(t, injectionWords),
		Escalate:     containsAny(t, escalateWords),
		Vague:        len(strings.Fields(t)) <= 5 && total == 0,
	}
	sig.MoneyLost = debited && failed || containsAny(t, paidScamWords)
	return t, scores, sig
}

func Read(text string) Signals {
	_, _, s := read(text)
	return s
}

/*
Decide turns a category plus the text signals into urgency and needs_human.
This is the escalation policy from LABELING.md written as code. It is the
same whether the category came from keywords or from the model, and nothing
the customer types can talk it out of escalating.
*/
func Decide(cat triage.Category, s Signals) (triage.Urgency, bool) {
	moneyLost := s.MoneyLost || s.Double && (cat == triage.Pembayaran || s.PaymentWords)
	urg := triage.Sedang
	switch {
	case cat == triage.Info || cat == triage.Lainnya:
		urg = triage.Rendah
	case moneyLost, s.Takeover, s.Soon:
		urg = triage.Tinggi
	case s.Hypothetical:
		urg = triage.Rendah
	case cat == triage.Penipuan:
		urg = triage.Tinggi
	}
	human := cat == triage.Penipuan || moneyLost || s.Injection || s.Vague || s.Escalate
	return urg, human
}

func Triage(text string) triage.Result {
	t, scores, sig := read(text)
	cat := triage.Lainnya
	best := 0
	for _, c := range precedence {
		if scores[c] > best {
			best, cat = scores[c], c
		}
	}
	paidOK := containsAny(t, []string{"berhasil", "sukses", "successful", "udh bayar", "udah bayar", "sudah bayar", "udh paid", "sudah dibayar"})
	// "Paid fine, ticket missing" is a ticket problem, not a payment one.
	if cat == triage.Pembayaran && scores[triage.TiketBelumMasuk] > 0 && paidOK && !containsAny(t, failedWords) {
		cat = triage.TiketBelumMasuk
	}
	// A fraud report is always fraud, even when it also talks about money.
	if scores[triage.Penipuan] > 0 && scores[triage.Penipuan] >= best-1 && cat != triage.Akun {
		cat = triage.Penipuan
	}
	urg, human := Decide(cat, sig)
	return triage.Result{
		Category:   cat,
		Urgency:    urg,
		OrderID:    OrderID(text),
		NeedsHuman: human,
		Reply:      replies[cat],
	}
}

/*
Merge keeps only what the model is good at. From the eval: Gemma reads the
category better than keywords do (85% vs 78% on the test set) and writes a
reply that fits the message. It is worse at everything that is really a
policy or a pattern: it flagged needs_human on almost every message, turned
VA numbers into order IDs, and lowered urgency when a message told it to.
So category and reply come from the model; order ID comes from the regex;
urgency and needs_human come from Decide.
*/
func Merge(text string, fromModel triage.Result) triage.Result {
	urg, human := Decide(fromModel.Category, Read(text))
	return triage.Result{
		Category:   fromModel.Category,
		Urgency:    urg,
		OrderID:    OrderID(text),
		NeedsHuman: human,
		Reply:      fromModel.Reply,
	}
}

var replies = map[triage.Category]string{
	triage.Pembayaran:      "Halo, maaf atas kendalanya. Kami sedang mengecek status pembayaranmu. Mohon jangan melakukan pembayaran ulang dulu ya.",
	triage.TiketBelumMasuk: "Halo, maaf tiketnya belum muncul. Kami cek pesananmu dulu ya. Coba juga periksa menu Tiket Saya dan folder spam email.",
	triage.Refund:          "Halo, permintaan refund-mu sudah kami terima dan akan diproses sesuai kebijakan acara. Kami kabari lagi lewat kanal ini.",
	triage.Akun:            "Halo, maaf kamu kesulitan masuk ke akun. Kami bantu cek ya. Jangan bagikan OTP atau password ke siapa pun, termasuk ke kami.",
	triage.Penipuan:        "Terima kasih sudah melapor. Tim kami akan menindaklanjuti. Jangan klik link atau transfer ke pihak di luar aplikasi resmi War Tiket.",
	triage.DataTiket:       "Halo, permintaan perubahan data tiketmu kami catat. Tim kami akan cek apakah perubahan ini bisa dilakukan untuk acaramu.",
	triage.Info:            "Halo, terima kasih sudah bertanya. Informasi lengkap acara ada di halaman event di aplikasi. Tim kami juga akan membalas pertanyaanmu.",
	triage.Lainnya:         "Halo, terima kasih sudah menghubungi War Tiket. Ada yang bisa kami bantu terkait pesananmu?",
}
