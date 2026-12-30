package modelauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/cachewire"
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
	if socket.fullReason(settings, [][sha256.Size]byte{first, result, next}) != "" {
		t.Fatal("matching prefix and new input should continue")
	}
	if socket.fullReason(settings, [][sha256.Size]byte{first, next, result}) != "history_changed" ||
		socket.fullReason(next, [][sha256.Size]byte{first, result, next}) != "settings_changed" ||
		socket.fullReason(settings, [][sha256.Size]byte{first, result}) != "empty_suffix" {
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
	trace, _ := new(cachewire.History).NewTask("", "").WithAttempt(ctx, slog.New(slog.DiscardHandler), "", 1, "main", "thread")
	response, err = provider.StreamResponse(trace, request, profile, nil)
	if err != nil || response.ID != "http" || upgrades.Load() != 1 || posts.Load() != 1 {
		t.Fatalf("fallback response = %+v, err = %v", response, err)
	}
	delta, full := <-requests, <-requests
	prefix := cachewire.FromContext(trace)
	deltaBytes, _ := json.Marshal(delta)
	fullBytes, _ := json.Marshal(full)
	if prefix.Continued || prefix.Transport != "sse" || prefix.FullReason != "previous_response_not_found" || prefix.SentBytes != len(deltaBytes)+len(fullBytes) {
		t.Fatalf("fallback attribution: %+v want %d+%d", prefix, len(deltaBytes), len(fullBytes))
	}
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

func TestChatGPTPreconnectAndDelta(t *testing.T) {
	var upgrades, frames atomic.Int32
	sizes := make(chan int, 2)
	provider := socketFixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		upgrades.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Thread-Id") != "thread" || r.Header.Get("Session-Id") != "session" || r.Header.Get("Authorization") == "" {
			t.Error("wrong handshake")
		}
		w.Header().Set("X-Codex-Turn-State", "handshake")
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		for i := 0; i < 2; i++ {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			frames.Add(1)
			sizes <- len(data)
			if bytes.Contains(data, []byte("previous_response_id")) != (i == 1) {
				t.Error("wrong continuation")
			}
			reply := `{"type":"response.completed","response":{"id":"resp","status":"completed","output":[],"usage":{"input_tokens":100,"output_tokens":1}}}`
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(reply)); err != nil {
				return
			}
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := socketFixtureRequest("thread")
	provider.Preconnect(ctx, *req.PromptCache)
	provider.Preconnect(ctx, *req.PromptCache)
	if upgrades.Load() != 1 || frames.Load() != 0 {
		t.Fatal("preconnect must only handshake once")
	}
	history := new(cachewire.History)
	for i := 0; i < 2; i++ {
		trace, _ := history.NewTask("", "").WithAttempt(ctx, slog.New(slog.DiscardHandler), "", 1, "main", "thread")
		if i == 1 {
			req.Input = model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("request")}, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("again")})
		}
		resp, err := provider.StreamResponse(trace, req, model.ModelProfile{Model: req.Model}, nil)
		if err != nil {
			t.Fatal(err)
		}
		prefix := cachewire.FromContext(trace)
		if prefix.Transport != "websocket" || prefix.Preconnected != (i == 0) || prefix.Continued != (i == 1) || prefix.SentBytes != <-sizes || !prefix.Observed {
			t.Fatalf("step %d: %+v", i, prefix)
		}
		if i == 0 && (resp.PromptCacheTurnState != "handshake" || prefix.FullReason != "no_previous_response") {
			t.Fatal("missing handshake metadata")
		}
	}
	if upgrades.Load() != 1 || frames.Load() != 2 {
		t.Fatal("did not reuse the connection")
	}
}

func TestChatGPTPreconnectSkip(t *testing.T) {
	var requests atomic.Int32
	provider := socketFixtureProvider(t, func(w http.ResponseWriter, r *http.Request) { requests.Add(1); w.WriteHeader(400) })
	hint := *socketFixtureRequest("thread").PromptCache
	t.Setenv("LUNE_CHATGPT_TRANSPORT", "sse")
	provider.Preconnect(t.Context(), hint)
	t.Setenv("LUNE_CHATGPT_TRANSPORT", "")
	c := provider.manager.memory["fixture"]
	c.Expiry = time.Now()
	provider.manager.memory["fixture"] = c
	provider.Preconnect(t.Context(), hint)
	if requests.Load() != 0 {
		t.Fatal("unexpected dial or refresh")
	}
}

func TestChatGPTPreconnectReservation(t *testing.T) {
	var pool chatGPTSocketPool
	key := chatGPTSocketKey{thread: "test"}
	s, _ := pool.acquire(t.Context(), key, true)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, why := pool.acquire(ctx, key, false); got != nil || why != "canceled" {
		t.Fatal("canceled wait acquired connection")
	}
	done := make(chan *chatGPTSocket, 1)
	go func() { got, _ := pool.acquire(t.Context(), key, false); done <- got }()
	pool.release(key, s, true)
	got := <-done
	if got != s {
		t.Fatal("foreground request did not claim handshake")
	}
	pool.release(key, got, false)
}

func TestChatGPTPoolEviction(t *testing.T) {
	var pool chatGPTSocketPool
	ctx := t.Context()
	for i := 0; i < chatGPTSocketLimit; i++ {
		key := chatGPTSocketKey{thread: fmt.Sprint(i)}
		s, _ := pool.acquire(ctx, key, false)
		if i != 0 {
			pool.release(key, s, true)
			// Consecutive releases can share a clock tick on Windows.
			if i == 1 {
				pool.mu.Lock()
				s.idleSince = s.idleSince.Add(-time.Second)
				pool.mu.Unlock()
			}
		}
	}
	defer func() {
		for k, s := range pool.sockets {
			if s.timer != nil {
				s.timer.Stop()
			}
			pool.release(k, s, false)
		}
	}()
	extra := chatGPTSocketKey{thread: "extra"}
	if s, reason := pool.acquire(ctx, extra, true); s != nil || reason != "pool_full" {
		t.Fatal("speculative eviction")
	}
	s, _ := pool.acquire(ctx, extra, false)
	if s == nil || len(pool.sockets) != chatGPTSocketLimit || pool.sockets[chatGPTSocketKey{thread: "0"}] == nil || pool.sockets[chatGPTSocketKey{thread: "1"}] != nil {
		t.Fatal("expected oldest idle eviction")
	}
}

func TestChatGPTFailedPreconnectDoesNotBackOffGeneration(t *testing.T) {
	var upgrades atomic.Int32
	provider := socketFixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("unexpected fallback")
			w.WriteHeader(400)
			return
		}
		if upgrades.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		if _, _, err = conn.Read(r.Context()); err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"real","status":"completed","output":[]}}`))
	})
	req := socketFixtureRequest("thread")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	provider.Preconnect(ctx, *req.PromptCache)
	result, err := provider.StreamResponse(ctx, req, model.ModelProfile{Model: req.Model}, nil)
	if err != nil || result.ID != "real" || upgrades.Load() != 2 {
		t.Fatalf("failed preconnect affected generation: %v", err)
	}
}

func TestChatGPTClosedIdleSocketReplaced(t *testing.T) {
	var pool chatGPTSocketPool
	key := chatGPTSocketKey{thread: "thread"}
	s, _ := pool.acquire(t.Context(), key, false)
	closed := make(chan struct{})
	s.closed = closed
	pool.release(key, s, true)
	close(closed)
	replacement, why := pool.acquire(t.Context(), key, false)
	if replacement == nil || replacement == s || why != "socket_closed" {
		t.Fatal("closed socket reused or fallback lost")
	}
	pool.release(key, replacement, false)
}

func TestChatGPTTriggerUsesNormalTransport(t *testing.T) {
	provider := socketFixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Error("wrong compaction endpoint")
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var frame struct {
			Input      []struct{ Type string }
			Management json.RawMessage `json:"context_management"`
		}
		if json.Unmarshal(data, &frame) != nil || len(frame.Input) != 3 || frame.Input[0].Type != "message" || frame.Input[1].Type != "message" || frame.Input[2].Type != "compaction_trigger" || len(frame.Management) > 0 {
			t.Errorf("invalid checkpoint request: %v, management size %d", frame.Input, len(frame.Management))
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"response.completed","response":{"status":"completed","output":[{"type":"compaction","encrypted_content":"checkpoint"}]}}`))
	})
	req := socketFixtureRequest("thread")
	req.Input = model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("example")})
	req.ContextManagement = model.ServerCompaction(1500)
	response, err := provider.CompactResponse(t.Context(), req, model.ModelProfile{Model: req.Model})
	if err != nil || !response.Complete() || len(req.Input.Items) != 1 || len(req.ContextManagement) != 1 {
		t.Fatalf("trigger: %v", err)
	}
	if (&accountProvider{kind: OpenRouter}).ProtocolCapabilities().Compaction.Explicit {
		t.Fatal("capability leaked to another provider")
	}
}
