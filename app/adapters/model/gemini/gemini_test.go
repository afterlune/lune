package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestGeminiStreamsNativePartsAndMatchesParallelToolResults(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests++
		if req.Header.Get("x-goog-api-key") != "test-key" || req.URL.Query().Has("key") {
			t.Error("Gemini API key must use the header")
		}
		var body struct {
			Contents          []content        `json:"contents"`
			SystemInstruction content          `json:"systemInstruction"`
			Tools             []map[string]any `json:"tools"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		switch requests {
		case 1:
			if req.URL.Path != "/v1beta/models/gemini-test:streamGenerateContent" || req.URL.Query().Get("alt") != "sse" {
				t.Errorf("stream endpoint %s", req.URL)
			}
			if len(body.SystemInstruction.Parts) != 1 || len(body.Tools) != 1 || len(body.Contents) != 1 || len(body.Contents[0].Parts) != 3 {
				t.Errorf("invalid native request %#v", body)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			event(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"before ","thought":true},{"functionCall":{"name":"echo","args":{"index":1}},"thoughtSignature":"opaque-first"}]}}]}`)
			event(w, `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"remote-id","name":"echo","args":{"index":2}}}]}}]}`)
			event(w, `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":3,"candidatesTokenCount":5,"thoughtsTokenCount":2,"totalTokenCount":17}}`)
		case 2:
			if req.URL.Path != "/v1beta/models/gemini-test:generateContent" {
				t.Errorf("request endpoint %s", req.URL)
			}
			if len(body.Contents) != 3 || len(body.Contents[1].Parts) != 3 || len(body.Contents[2].Parts) != 2 {
				t.Errorf("expected user, original model turn, parallel results: %#v", body.Contents)
			} else {
				original := string(body.Contents[1].Parts[1])
				if !strings.Contains(original, `"thoughtSignature":"opaque-first"`) || strings.Contains(original, `"id":`) {
					t.Errorf("native first call changed: %s", original)
				}
				first, second := string(body.Contents[2].Parts[0]), string(body.Contents[2].Parts[1])
				if !strings.Contains(second, `"mimeType":"video/mp4"`) || !strings.Contains(second, `"mimeType":"audio/flac"`) || !strings.Contains(second, `"data":"Yw=="`) {
					t.Errorf("missing media in functionResponse %s", second)
				}
				if strings.Contains(first, `"id":`) || !strings.Contains(first, `"output":"first"`) ||
					!strings.Contains(second, `"id":"remote-id"`) || !strings.Contains(second, `"output":"second"`) {
					t.Errorf("tool result correlation changed: %s %s", first, second)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"candidates":[{"finishReason":"STOP","content":{"role":"model","parts":[{"text":"done","thoughtSignature":"opaque-text"}]}}]}`)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p, err := Adapter(server.Client()).NewProvider("demo", model.ProviderConfig{BaseURL: server.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	request := model.ModelRequest{Instructions: "system rules", Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageContentParts(
			model.InputText{Text: "read inputs"}, model.InputImage{ImageURL: "data:image/png;base64,YQ=="}, model.InputAudio{Format: "wav", Data: "Yg=="},
		)}), Tools: []model.ResponseTool{model.FunctionTool{Name: "echo", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}
	profile := model.ModelProfile{Model: "gemini-test"}
	var starts, toolEnds, reasoning, completed int
	reply, err := p.StreamResponse(ctx, request, profile, func(event model.ModelStreamEvent) error {
		switch event.Type {
		case model.ModelStreamToolCompleted:
			toolEnds++
			if event.ToolCall == nil || event.ToolCall.Arguments == "" {
				t.Fatal("missing completed arguments")
			}
		case model.ModelStreamToolStarted:
			starts++
		case model.ModelStreamReasoningDelta:
			reasoning++
		case model.ModelStreamCompleted:
			completed++
			if event.Response.ProviderContext != nil {
				t.Error("stream event retained private context")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if starts != 2 || toolEnds != starts || reasoning != 1 || completed != 1 || reply.Usage.OutputTokens != 7 || reply.Usage.TotalTokens != 17 || reply.Usage.InputTokensDetails.CachedTokens != 3 {
		t.Fatalf("events starts=%d reasoning=%d completed=%d usage=%+v", starts, reasoning, completed, reply.Usage)
	}
	first, second := reply.Output[0].(model.OutputFunctionCall), reply.Output[1].(model.OutputFunctionCall)
	if first.CallID == "" || first.CallID == second.CallID || second.CallID != "remote-id" {
		t.Fatalf("call IDs = %q, %q", first.CallID, second.CallID)
	}
	portable, err := json.Marshal(reply)
	if err != nil || strings.Contains(string(portable), "opaque-first") {
		t.Fatalf("portable response leaked provider state: %s %v", portable, err)
	}
	marker := *reply.ProviderContext
	marker.ItemCount = 2
	request.Input.Items = append(request.Input.Items, marker,
		model.InputFunctionCall{CallID: first.CallID, Name: first.Name, Arguments: first.Arguments},
		model.InputFunctionCall{CallID: second.CallID, Name: second.Name, Arguments: second.Arguments},
		model.InputFunctionCallOutput{CallID: first.CallID, Output: model.NewToolOutputText("first")},
		model.InputFunctionCallOutput{CallID: second.CallID, Output: model.NewToolOutputParts(model.InputText{Text: "second"}, model.InputAudio{Format: "flac", Data: "Yg=="}, model.InputVideo{Format: "mp4", Data: "Yw=="})},
	)
	result, err := p.CreateResponse(ctx, request, profile)
	if err != nil || result.Status != "completed" || result.ProviderContext == nil {
		t.Fatalf("result=%#v error=%v", result, err)
	}
}

func TestGeminiRequestFailures(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		status   int
		payload  string
		stream   bool
		category model.ErrorCategory
	}{
		{"rate limit", 429, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"private detail"}}`, false, model.ErrorRateLimit},
		{"safety", 200, `{"promptFeedback":{"blockReason":"SAFETY"}}`, false, model.ErrorInvalidRequest},
		{"truncated stream", 200, `{"candidates":[{"content":{"parts":[{"text":"partial"}]}}],"usageMetadata":{"totalTokenCount":5}}`, true, model.ErrorNetwork},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(scenario.status)
				if scenario.stream {
					event(w, scenario.payload)
				} else {
					_, _ = io.WriteString(w, scenario.payload)
				}
			}))
			defer server.Close()
			p, err := Adapter(server.Client()).NewProvider("demo", model.ProviderConfig{BaseURL: server.URL, APIKey: "test"})
			if err != nil {
				t.Fatal(err)
			}
			request := model.ModelRequest{Input: model.NewResponseInputText("hello")}
			profile := model.ModelProfile{Model: "gemini-test"}
			var response *model.ModelResponse
			if scenario.stream {
				response, err = p.StreamResponse(t.Context(), request, profile, nil)
			} else {
				response, err = p.CreateResponse(t.Context(), request, profile)
			}
			var failure *model.RequestError
			if !errors.As(err, &failure) || failure.Category != scenario.category || strings.Contains(err.Error(), "private detail") {
				t.Fatalf("failure=%v, expected %s", err, scenario.category)
			}
			if scenario.stream && (response == nil || response.Usage.TotalTokens != 5) {
				t.Fatalf("lost usage: %#v", response)
			}
		})
	}
}

func TestGeminiCancellation(t *testing.T) {
	entered := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(entered)
		<-r.Context().Done()
	}))
	defer server.Close()
	p, err := Adapter(server.Client()).NewProvider("demo", model.ProviderConfig{BaseURL: server.URL, APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := p.StreamResponse(ctx, model.ModelRequest{Input: model.NewResponseInputText("hello")}, model.ModelProfile{Model: "gemini-test"}, nil)
		done <- err
	}()
	select {
	case <-entered:
		cancel()
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reach server")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not cancel")
	}
}

func event(w http.ResponseWriter, data string) {
	_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func TestRuntimeUpdatesStayInGeminiHistory(t *testing.T) {
	input := model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleDeveloper, Content: model.NewMessageText("fixed")},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("plan")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("ready")},
		model.InputMessage{Role: model.RoleDeveloper, Content: model.NewMessageText("[Runtime context]\nMode: Normal")},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("implement")},
	)
	body, err := encodeRequest(model.ModelRequest{Input: input}, model.ModelProfile{}, "test", "")
	if err != nil {
		t.Fatal(err)
	}
	system, _ := json.Marshal(body.SystemInstruction)
	history, _ := json.Marshal(body.Contents)
	if !strings.Contains(string(system), "fixed") || strings.Contains(string(system), "Mode: Normal") || !strings.Contains(string(history), "Mode: Normal") {
		t.Fatalf("system=%s history=%s", system, history)
	}
}

func TestGeminiCacheCounterPresence(t *testing.T) {
	for _, raw := range []string{`{"usageMetadata":{"promptTokenCount":5}}`, `{"usageMetadata":{"promptTokenCount":5,"cachedContentTokenCount":0}}`} {
		r := newReply("test", "scope", nil)
		if err := r.accept([]byte(raw)); err != nil || r.response.Usage.InputTokensDetails.HasCacheRead() != strings.Contains(raw, "cachedContent") {
			t.Fatal(raw, err)
		}
	}
}
