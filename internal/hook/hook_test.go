package hook

import (
	"errors"
	"testing"
	"time"
)

func TestVerify(t *testing.T) {
	key := []byte("rahasia")
	body := []byte(`{"message_id":"1"}`)
	now := time.Unix(1_800_000_000, 0)
	sig := Sign(key, now.Unix(), body)
	ts := "1800000000"

	if err := Verify(key, ts, sig, body, now.Add(time.Minute), 5*time.Minute); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	cases := []struct {
		name          string
		ts, sig, body string
		at            time.Time
		want          error
	}{
		{"tampered body", ts, sig, `{"message_id":"2"}`, now, ErrBadSignature},
		{"other timestamp", "1800000001", sig, string(body), now, ErrBadSignature},
		{"too old", ts, sig, string(body), now.Add(10 * time.Minute), ErrBadTimestamp},
		{"from the future", ts, sig, string(body), now.Add(-10 * time.Minute), ErrBadTimestamp},
		{"missing", "", "", string(body), now, ErrNoSignature},
		{"garbage ts", "kemarin", sig, string(body), now, ErrBadTimestamp},
	}
	for _, c := range cases {
		if err := Verify(key, c.ts, c.sig, []byte(c.body), c.at, 5*time.Minute); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, err, c.want)
		}
	}
}
