/*
Package cassette stores what the real model answered during an eval run, so
the load test can replay those exact answers at the latency they really
took. Load testing a real 4B model on a laptop would measure the laptop, not
the service, and it would take hours. The cassette keeps the answers honest
and the runs short.
*/
package cassette

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

type Entry struct {
	Key           string          `json:"key"`
	PromptVersion string          `json:"prompt_version"`
	Model         string          `json:"model"`
	Schema        bool            `json:"schema"`
	Responses     []string        `json:"responses"`
	CallLatencies []time.Duration `json:"call_latencies_ns"`
	PromptTokens  int             `json:"prompt_tokens"`
	OutputTokens  int             `json:"completion_tokens"`
}

func Key(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])[:16]
}

func Load(path string) (map[string]Entry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]Entry{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for line := 1; sc.Scan(); line++ {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var e Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, line, err)
		}
		out[e.Key] = e
	}
	return out, sc.Err()
}

func Write(path string, entries []Entry) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			f.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
