package modeladapters_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/adapters/model"
)

func TestPortableModelRoundTrip(t *testing.T) {
	for _, tc := range []struct{ protocol, first, last string }{
		{"responses", `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"plan"}]},{"type":"function_call","call_id":"a","name":"read","arguments":"{}"}]}`, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`},
		{"chat-completions", `{"choices":[{"message":{"role":"assistant","content":"plan","tool_calls":[{"id":"a","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`},
		{"anthropic-messages", `{"type":"message","role":"assistant","content":[{"type":"text","text":"plan"},{"type":"tool_use","id":"a","name":"read","input":{}}],"stop_reason":"tool_use"}`, `{"type":"message","role":"assistant","content":[{"type":"text","text":"done"}],"stop_reason":"end_turn"}`},
		{"gemini-native", `{"candidates":[{"content":{"role":"model","parts":[{"text":"plan"},{"functionCall":{"name":"read","args":{}},"thoughtSignature":"opaque"}]},"finishReason":"STOP"}]}`, `{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}]}`},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			ctx := t.Context()
			var n, calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if n.Add(1) == 1 {
					fmt.Fprint(w, tc.first)
					return
				}
				for _, want := range []string{"plan", "evidence", "read"} {
					if !strings.Contains(string(body), want) {
						t.Errorf("missing %q after resume", want)
					}
				}
				if tc.protocol == "gemini-native" && !strings.Contains(string(body), "opaque") {
					t.Error("lost native tool signature")
				}
				fmt.Fprint(w, tc.last)
			}))
			defer server.Close()
			opts := modeladapters.Options{Protocol: tc.protocol, Model: "demo", APIKey: rand.Text(), BaseURL: server.URL, MaxOutputTokens: 128}
			makeModel := func(opts modeladapters.Options) lune.Model {
				m, err := modeladapters.New(opts)
				if err != nil {
					t.Fatal(err)
				}
				return m
			}
			cfg := lune.Config{Model: makeModel(opts), Store: &lune.Memory{}, Limits: lune.Limits{MaxSteps: 1}, Tools: []lune.Tool{{Definition: lune.Definition{Name: "read", Schema: `{"type":"object","properties":{}}`}, Run: lune.TextTool(func(context.Context, string) (string, error) { calls.Add(1); return "evidence", nil })}}, Authorize: func(ctx context.Context, _ lune.Definition, _ lune.Call) (context.Context, error) { return ctx, nil }}
			s, err := lune.NewSession(cfg)
			if err != nil {
				t.Fatal(err)
			}
			first, err := s.Run(ctx, "start")
			if err != nil || first.Status != lune.StatusBudget {
				t.Fatal(first.Status, err)
			}
			id := s.ID()
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			other := opts
			other.Model = "other"
			cfg.Model = makeModel(other)
			if _, err = lune.OpenSession(ctx, id, cfg); err == nil {
				t.Fatal("accepted different model")
			}
			cfg.Model = makeModel(opts)
			cfg.Limits.MaxSteps = 0
			s, err = lune.OpenSession(ctx, id, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			e, err := s.Resume(ctx)
			if err != nil {
				t.Fatal(err)
			}
			result, err := e.Wait(ctx)
			if err != nil || result.Answer != "done" || calls.Load() != 1 || n.Load() != 2 {
				t.Fatal(result.Status, calls.Load(), n.Load(), err)
			}
		})
	}
}

func TestPortableStreamBatchAndMedia(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if requests.Add(1) == 1 {
			fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","call_id":"one","name":"read","arguments":"{}"},{"type":"function_call","call_id":"two","name":"read","arguments":"{}"}]}}`)
			fmt.Fprintln(w)
			return
		}
		var payload struct {
			Input []struct {
				Type string `json:"type"`
			}
		}
		if err := json.Unmarshal(b, &payload); err != nil || len(payload.Input) != 5 || payload.Input[2].Type != "function_call" || payload.Input[3].Type != "function_call_output" {
			t.Errorf("lost batch order: %+v", payload)
		}
		fmt.Fprintln(w, `data: {"type":"response.output_text.delta","delta":"ok"}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()
	opts := modeladapters.Options{Protocol: "responses", Model: "demo", BaseURL: srv.URL, Stream: true, APIKey: rand.Text()}
	m, err := modeladapters.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Next(t.Context(), lune.Request{Context: []lune.Entry{{User: lune.Content{lune.Binary("video/mp4", []byte{1})}}}}); !errors.Is(err, lune.ErrUnsupportedMedia) {
		t.Fatal(err)
	}
	var delta string
	s, err := lune.NewSession(lune.Config{Model: m, Delta: func(text string) { delta += text }, Tools: []lune.Tool{{Definition: lune.Definition{Name: "read"}, Run: lune.TextTool(func(context.Context, string) (string, error) { return "result", nil })}}, Authorize: func(ctx context.Context, _ lune.Definition, _ lune.Call) (context.Context, error) { return ctx, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	result, err := s.Run(t.Context(), "go")
	if err != nil || result.Answer != "ok" || delta != "ok" || requests.Load() != 2 {
		t.Fatal(result.Status, delta, requests.Load(), err)
	}
}

func TestPortableRejectsIncompleteBatches(t *testing.T) {
	for _, tc := range []struct{ protocol, body string }{
		{"responses", `{"status":"incomplete","output":[{"type":"function_call","call_id":"a","name":"read","arguments":"{}"}]}`},
		{"responses", `{"status":"completed","output":[{"type":"function_call","status":"incomplete","call_id":"a","name":"read","arguments":"{}"}]}`},
		{"responses", `data: {"type":"response.incomplete","response":{"output":[{"type":"function_call","call_id":"a","name":"read","arguments":"{}"}]}}`},
		{"chat-completions", `{"choices":[{"message":{"role":"assistant","content":"plan","tool_calls":[{"id":"a","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":"length"}]}`},
		{"anthropic-messages", `{"type":"message","role":"assistant","content":[{"type":"tool_use","id":"a","name":"read","input":{}}],"stop_reason":"max_tokens"}`},
		{"gemini-native", `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"read","args":{}},"thoughtSignature":"opaque"}]},"finishReason":"MAX_TOKENS"}]}`},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			stream := strings.HasPrefix(tc.body, "data: ")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				fmt.Fprint(w, tc.body+"\n\n")
			}))
			defer srv.Close()
			m, err := modeladapters.New(modeladapters.Options{Protocol: tc.protocol, Model: "demo", APIKey: rand.Text(), BaseURL: srv.URL, MaxOutputTokens: 128, Stream: stream})
			if err != nil {
				t.Fatal(err)
			}
			turn, err := m.Next(t.Context(), lune.Request{Context: []lune.Entry{{User: lune.TextContent("start")}}})
			if err == nil || err.Error() != "model did not complete its response" || len(turn.Calls) != 0 {
				t.Fatalf("turn=%+v err=%v", turn, err)
			}
		})
	}
}
