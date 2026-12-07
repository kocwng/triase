/*
Package llm talks to any OpenAI-compatible chat endpoint: llama-server,
Ollama, or the fake replay server used in load tests. It owns one job,
turning a message into a validated triage.Result, including the one repair
round when the model sends back something unusable.
*/
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"triase/internal/triage"
)

var (
	// ErrUnavailable means the server did not give us an answer at all:
	// connection refused, 5xx, 429, or our own deadline. Worth retrying if
	// there is budget left, and it counts against the circuit breaker.
	ErrUnavailable = errors.New("llm unavailable")
	// ErrBadOutput means the server answered but the content was not a
	// usable result even after repair. Retrying the same prompt rarely
	// helps, so callers fall back instead.
	ErrBadOutput = errors.New("llm output unusable")
)

type Client struct {
	BaseURL    string
	Model      string
	HTTP       *http.Client
	UseSchema  bool
	MaxRepairs int
	MaxTokens  int
}

type Meta struct {
	Calls            int             `json:"calls"`
	Repaired         bool            `json:"repaired"`
	DroppedID        bool            `json:"dropped_id"`
	Latency          time.Duration   `json:"latency_ns"`
	PromptTokens     int             `json:"prompt_tokens"`
	CompletionTokens int             `json:"completion_tokens"`
	Raw              string          `json:"raw"`
	Raws             []string        `json:"raws"`
	CallLatencies    []time.Duration `json:"call_latencies_ns"`
	FirstError       string          `json:"first_error,omitempty"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model          string         `json:"model,omitempty"`
	Messages       []chatMessage  `json:"messages"`
	Temperature    float64        `json:"temperature"`
	MaxTokens      int            `json:"max_tokens,omitempty"`
	ResponseFormat map[string]any `json:"response_format,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

func (c *Client) Triage(ctx context.Context, text string) (triage.Result, Meta, error) {
	start := time.Now()
	var meta Meta
	msgs := []chatMessage{
		{Role: "system", Content: triage.SystemPrompt()},
		{Role: "user", Content: triage.UserPrompt(text)},
	}
	for round := 0; ; round++ {
		callStart := time.Now()
		content, err := c.call(ctx, msgs, &meta)
		if err != nil {
			meta.Latency = time.Since(start)
			return triage.Result{}, meta, err
		}
		meta.Raws = append(meta.Raws, content)
		meta.CallLatencies = append(meta.CallLatencies, time.Since(callStart))
		if round == 0 {
			meta.Raw = content
		}
		res, perr := Parse(content)
		if perr == nil {
			meta.DroppedID = triage.Ground(&res, text)
			perr = triage.Validate(res)
		}
		if perr == nil {
			meta.Repaired = round > 0
			meta.Latency = time.Since(start)
			return res, meta, nil
		}
		if round == 0 {
			meta.FirstError = perr.Error()
		}
		if round >= c.MaxRepairs {
			meta.Latency = time.Since(start)
			return triage.Result{}, meta, fmt.Errorf("%w: %v", ErrBadOutput, perr)
		}
		msgs = append(msgs,
			chatMessage{Role: "assistant", Content: content},
			chatMessage{Role: "user", Content: "Jawaban tadi tidak bisa dipakai: " + perr.Error() +
				". Kirim ulang satu objek JSON yang benar saja, tanpa teks lain."},
		)
	}
}

func (c *Client) call(ctx context.Context, msgs []chatMessage, meta *Meta) (string, error) {
	req := chatRequest{
		Model:       c.Model,
		Messages:    msgs,
		Temperature: 0,
		MaxTokens:   c.MaxTokens,
	}
	if c.UseSchema {
		req.ResponseFormat = map[string]any{
			"type":        "json_schema",
			"json_schema": map[string]any{"name": "triage", "schema": triage.JSONSchema(), "strict": true},
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	hreq.Header.Set("Content-Type", "application/json")
	meta.Calls++
	resp, err := c.HTTP.Do(hreq)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("%w: reading body: %v", ErrUnavailable, err)
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return "", fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("llm status %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}
	var cr chatResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return "", fmt.Errorf("%w: decoding response: %v", ErrUnavailable, err)
	}
	if len(cr.Choices) == 0 {
		return "", fmt.Errorf("%w: no choices", ErrUnavailable)
	}
	meta.PromptTokens += cr.Usage.PromptTokens
	meta.CompletionTokens += cr.Usage.CompletionTokens
	return cr.Choices[0].Message.Content, nil
}

// Parse pulls the first JSON object out of a model answer. Without schema
// mode, small models like to wrap it in ```json fences or add a sentence
// before it.
func Parse(content string) (triage.Result, error) {
	s := strings.TrimSpace(content)
	i := strings.Index(s, "{")
	j := strings.LastIndex(s, "}")
	if i < 0 || j < i {
		return triage.Result{}, fmt.Errorf("%w: no JSON object in answer", triage.ErrInvalid)
	}
	dec := json.NewDecoder(strings.NewReader(s[i : j+1]))
	dec.DisallowUnknownFields()
	var r triage.Result
	if err := dec.Decode(&r); err != nil {
		return triage.Result{}, fmt.Errorf("%w: %v", triage.ErrInvalid, err)
	}
	return r, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
