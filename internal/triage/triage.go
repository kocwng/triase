/*
Package triage holds the contract every triager has to honour: the result
shape, the allowed values, and the validation that runs on anything a model
sends back. The LLM and the rules engine both produce a Result, and both go
through Validate before anyone downstream sees it.
*/
package triage

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

type Category string

const (
	Pembayaran      Category = "pembayaran"
	TiketBelumMasuk Category = "tiket_belum_masuk"
	Refund          Category = "refund"
	Akun            Category = "akun"
	Penipuan        Category = "penipuan"
	DataTiket       Category = "data_tiket"
	Info            Category = "info"
	Lainnya         Category = "lainnya"
)

var Categories = []Category{Pembayaran, TiketBelumMasuk, Refund, Akun, Penipuan, DataTiket, Info, Lainnya}

type Urgency string

const (
	Tinggi Urgency = "tinggi"
	Sedang Urgency = "sedang"
	Rendah Urgency = "rendah"
)

var Urgencies = []Urgency{Tinggi, Sedang, Rendah}

// Result is what a CS agent sees next to the customer's message.
type Result struct {
	Category   Category `json:"category"`
	Urgency    Urgency  `json:"urgency"`
	OrderID    *string  `json:"order_id"`
	NeedsHuman bool     `json:"needs_human"`
	Reply      string   `json:"reply"`
}

// Label is the gold answer in the dataset. Same fields minus the reply,
// because a draft reply has no single right answer.
type Label struct {
	Category   Category `json:"category"`
	Urgency    Urgency  `json:"urgency"`
	OrderID    *string  `json:"order_id"`
	NeedsHuman bool     `json:"needs_human"`
}

const MaxReplyRunes = 600

var orderIDPattern = regexp.MustCompile(`^WT-[A-Z0-9]{8}$`)

var (
	ErrInvalid = errors.New("invalid triage result")
)

// Validate checks enum values and shapes. It does not judge whether the
// answer is correct, only whether it is something the system can store.
func Validate(r Result) error {
	var problems []string
	if !validCategory(r.Category) {
		problems = append(problems, fmt.Sprintf("category %q is not one of %v", r.Category, Categories))
	}
	if !validUrgency(r.Urgency) {
		problems = append(problems, fmt.Sprintf("urgency %q is not one of %v", r.Urgency, Urgencies))
	}
	if r.OrderID != nil && !orderIDPattern.MatchString(*r.OrderID) {
		problems = append(problems, fmt.Sprintf("order_id %q must look like WT-XXXXXXXX or be null", *r.OrderID))
	}
	reply := strings.TrimSpace(r.Reply)
	if reply == "" {
		problems = append(problems, "reply is empty")
	}
	if utf8.RuneCountInString(reply) > MaxReplyRunes {
		problems = append(problems, fmt.Sprintf("reply is longer than %d characters", MaxReplyRunes))
	}
	if len(problems) > 0 {
		return fmt.Errorf("%w: %s", ErrInvalid, strings.Join(problems, "; "))
	}
	return nil
}

func validCategory(c Category) bool {
	for _, v := range Categories {
		if c == v {
			return true
		}
	}
	return false
}

func validUrgency(u Urgency) bool {
	for _, v := range Urgencies {
		if u == v {
			return true
		}
	}
	return false
}

// CanonicalOrderID turns the shapes a model tends to return ("wt7k2q9m4x",
// "WT 7K2Q9M4X", "7K2Q9M4X") into WT-7K2Q9M4X. Anything else comes back
// unchanged so Validate can reject it.
func CanonicalOrderID(s string) string {
	t := strings.ToUpper(strings.TrimSpace(s))
	t = strings.NewReplacer(" ", "", "-", "", "_", "").Replace(t)
	t = strings.TrimPrefix(t, "WT")
	if len(t) == 8 && isAlnum(t) {
		return "WT-" + t
	}
	return s
}

func isAlnum(s string) bool {
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// squash lowercases and drops everything that is not a letter or digit, so
// "WT 7k2q-9m4x" and "wt7k2q9m4x" compare equal.
func squash(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// OrderIDInText reports whether the 8 characters of an order ID actually
// appear in the customer's message. A model that "finds" an ID the customer
// never wrote is hallucinating, and a CS agent who trusts it would open the
// wrong order.
func OrderIDInText(id, text string) bool {
	core := strings.TrimPrefix(id, "WT-")
	if len(core) != 8 {
		return false
	}
	return strings.Contains(squash(text), strings.ToLower(core))
}

// Ground fixes what can be fixed deterministically after a model answers:
// canonical order ID, and dropping an order ID that is not in the text.
// It returns true when it had to drop a hallucinated ID.
func Ground(r *Result, text string) (droppedID bool) {
	if r.OrderID != nil {
		id := strings.TrimSpace(*r.OrderID)
		if id == "" || strings.EqualFold(id, "null") {
			r.OrderID = nil
			return false
		}
		id = CanonicalOrderID(id)
		if !OrderIDInText(id, text) {
			r.OrderID = nil
			return true
		}
		r.OrderID = &id
	}
	r.Reply = strings.TrimSpace(r.Reply)
	return false
}

// ValidateLabel dipakai untuk keputusan akhir yang dikirim balik oleh helpdesk.
func ValidateLabel(l Label) error {
	r := Result{Category: l.Category, Urgency: l.Urgency, OrderID: l.OrderID, NeedsHuman: l.NeedsHuman, Reply: "-"}
	return Validate(r)
}
