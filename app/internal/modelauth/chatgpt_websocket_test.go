package modelauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/coder/websocket"
)

const wsFixtureOutput = `[{"type":"reasoning","id":"rs_1","encrypted_content":"encrypted"},{"type":"function_call","id":"fc_1","status":"completed","call_id":"first","name":"read_file","arguments":"{}"}]`

func socketFixtureProvider(t *testing.T, handler http.HandlerFunc) *accountProvider {
	t.Helper()
	t.Setenv("LUNE_CHATGPT_TRANSPORT", "")
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	manager := New(nil)
	manager.openai = server.URL + "/v1"
	manager.memory["fixture"] = credential{
		Account: Account{ID: "fixture", Kind: ChatGPT, Connected: true},
		Token:   "fixture-token", Expiry: time.Now().Add(time.Hour),
	}
	t.Cleanup(func() {
		pool := &manager.webSockets
		pool.mu.Lock()
		defer pool.mu.Unlock()
		for key, socket := range pool.sockets {
			if socket.timer != nil {
				socket.timer.Stop()
			}
			delete(pool.sockets, key)
			socket.close()
		}
	})
	return &accountProvider{manager: manager, name: "chatgpt:fixture", id: "fixture", kind: ChatGPT}
}

func TestChatGPTWebSocketContinuationRequiresSameRequestAndPrefix(t *testing.T) {
	first := sha256.Sum256([]byte("first"))
	result := sha256.Sum256([]byte("result"))
	next := sha256.Sum256([]byte("next"))
	settings := sha256.Sum256([]byte("settings"))
	socket := chatGPTSocket{responseID: "resp", request: settings, history: [][sha256.Size]byte{first, result}}
	if !socket.canContinue(settings, [][sha256.Size]byte{first, result, next}) {
		t.Fatal("matching prefix and new input should continue")
	}
	if socket.canContinue(settings, [][sha256.Size]byte{first, next, result}) ||
		socket.canContinue(next, [][sha256.Size]byte{first, result, next}) ||
		socket.canContinue(settings, [][sha256.Size]byte{first, result}) {
		t.Fatal("rewritten history, changed settings or empty suffix should send full input")
	}
}

func socketFixtureRequest(thread string) model.ModelRequest {
	return model.ModelRequest{
		Model: "gpt-6-luna", Instructions: "fixed instructions",
		Input:       model.NewResponseInputText("request"),
		PromptCache: &model.PromptCacheHint{Key: "session", ThreadID: thread},
	}
}

func TestChatGPTWebSocketContinuesAndFallsBackWithFullHistory(t *testing.T) {
	requests := make(chan map[string]json.RawMessage, 8)
	var upgrades, posts atomic.Int32
	provider := socketFixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			var body map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			requests <- body
			fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"http\",\"status\":\"completed\",\"output\":[]}}\n\n")
			return
		}
		connection := upgrades.Add(1)
		if r.Header.Get("Authorization") != "Bearer fixture-token" || r.Header.Get("session-id") != "session" {
			t.Error("missing WebSocket authentication or affinity")
		}
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer socket.CloseNow()
		for i := 0; i < 2; i++ {
			_, message, err := socket.Read(r.Context())
			if err != nil {
				return
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(message, &body); err != nil {
				t.Error(err)
				return
			}
			requests <- body
			_ = socket.Write(r.Context(), websocket.MessageText, []byte(`{"type":"codex.rate_limits"}`))
			if i == 1 && connection == 1 {
				_ = socket.Write(r.Context(), websocket.MessageText, []byte(`{"type":"error","status":400,"error":{"code":"previous_response_not_found"}}`))
				return
			}
			_ = socket.Write(r.Context(), websocket.MessageText, []byte(`{"type":"response.metadata","headers":{"X-Codex-Turn-State":"state-from-metadata"}}`))
			reply := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d","status":"completed","output":%s,"usage":{"input_tokens":2500,"input_tokens_details":{"cached_tokens":2048}}}}`, connection, wsFixtureOutput)
			if err := socket.Write(r.Context(), websocket.MessageText, []byte(reply)); err != nil {
				return
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	request := socketFixtureRequest("thread")
	profile := model.ModelProfile{Model: request.Model}
	response, err := provider.StreamResponse(ctx, request, profile, nil)
	if err != nil || response.ID != "resp_1" || response.PromptCacheTurnState != "state-from-metadata" ||
		response.Usage.InputTokensDetails.CachedTokens != 2048 {
		t.Fatalf("first response = %+v, err = %v", response, err)
	}
	first := <-requests
	if string(first["type"]) != `"response.create"` || len(first["stream"]) != 0 ||
		len(first["previous_response_id"]) != 0 || string(first["store"]) != "false" {
		t.Fatalf("unexpected WebSocket envelope: %v", first)
	}
	items := []model.InputItem{model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("request")}}
	for _, item := range response.Output {
		data, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, model.UnknownInputItem{Raw: data})
	}
	items = append(items, model.InputFunctionCallOutput{CallID: "first", Output: model.NewToolOutputText("result")})
	request.Input = model.NewResponseInputItems(items...)
	request.PromptCache.TurnState = response.PromptCacheTurnState
	response, err = provider.StreamResponse(ctx, request, profile, nil)
	if err != nil || response.ID != "http" || upgrades.Load() != 1 || posts.Load() != 1 {
		t.Fatalf("fallback response = %+v, err = %v", response, err)
	}
	delta, full := <-requests, <-requests
	if string(delta["previous_response_id"]) != `"resp_1"` ||
		!bytes.Contains(delta["input"], []byte(`"function_call_output"`)) ||
		bytes.Contains(delta["input"], []byte("fixed instructions")) {
		t.Fatalf("expected only new input on continuation, got %s", delta["input"])
	}
	if len(full["previous_response_id"]) != 0 || string(full["stream"]) != "true" ||
		!bytes.Contains(full["input"], []byte("fixed instructions")) || !bytes.Contains(full["input"], []byte("result")) {
		t.Fatalf("expected complete SSE history, got %s", full["input"])
	}
}

func TestChatGPTWebSocketDoesNotRepeatAfterDisconnect(t *testing.T) {
	var posts atomic.Int32
	provider := socketFixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			http.Error(w, "must not repeat generation", http.StatusBadRequest)
			return
		}
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer socket.CloseNow()
		if _, _, err := socket.Read(r.Context()); err != nil {
			t.Error(err)
			return
		}
		_ = socket.Write(r.Context(), websocket.MessageText, []byte(`{"type":"response.output_text.delta","delta":"partial"}`))
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	request := socketFixtureRequest("thread")
	var text strings.Builder
	_, err := provider.StreamResponse(ctx, request, model.ModelProfile{Model: request.Model}, func(event model.ModelStreamEvent) error {
		text.WriteString(event.Delta)
		return nil
	})
	var failure *model.RequestError
	if !errors.As(err, &failure) || failure.Retryable() || text.String() != "partial" || posts.Load() != 0 {
		t.Fatalf("drop should preserve partial output without replay: %q, %v, posts=%d", text.String(), err, posts.Load())
	}
}
