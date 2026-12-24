package modelruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestReadAPIKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"apikey":" test-key "}`), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := readAPIKey(path)
	if err != nil {
		t.Fatalf("readAPIKey: %v", err)
	}
	if key != "test-key" {
		t.Fatalf("key = %q, want trimmed key", key)
	}

	if err := os.WriteFile(path, []byte(`{"apikey":" "}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readAPIKey(path); err == nil {
		t.Fatal("expected an empty API key to fail")
	}
}

func TestNewResponseInputAcceptsGenericInputAndPreservesUnknownParts(t *testing.T) {
	input, err := NewResponseInput("hello")
	if err != nil {
		t.Fatalf("NewResponseInput string: %v", err)
	}
	if input.Text == nil || *input.Text != "hello" {
		t.Fatalf("unexpected string input: %#v", input)
	}

	payload := []map[string]any{{
		"type": "message",
		"role": "user",
		"content": []map[string]any{
			{"type": "input_text", "text": "inspect this"},
			{"type": "input_audio", "payload": map[string]any{"codec": "raw", "data": "opaque"}},
		},
	}}
	input, err = NewResponseInput(payload)
	if err != nil {
		t.Fatalf("NewResponseInput structured payload: %v", err)
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("marshal generic input: %v", err)
	}
	if !strings.Contains(string(encoded), `"type":"input_audio"`) || !strings.Contains(string(encoded), `"codec":"raw"`) {
		t.Fatalf("generic content was not preserved: %s", encoded)
	}

	if _, err := NewResponseInput(map[string]string{"type": "message"}); err == nil {
		t.Fatal("expected an object that is not a Responses input item list to fail")
	}
}

func TestCreateResponseSendsOneRequestWithoutManagingToolsOrHistory(t *testing.T) {
	requestCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("authorization = %q", got)
		}
		var request model.ResponseRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.Model != "test-model" || request.Input == nil || len(request.Tools) != 1 {
			t.Errorf("unexpected request: %#v", request)
		}
		_, _ = fmt.Fprint(w, `{"status":"completed","output":[{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{}"}]}`)
	}))
	defer server.Close()
	client := newClient("test-key", server.URL, server.Client())
	input, err := NewResponseInput("one request")
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.CreateResponse(context.Background(), model.ResponseRequest{
		Input: input,
		Tools: []model.ResponseTool{model.FunctionTool{Name: "read_file", Parameters: json.RawMessage("{}")}},
	})
	if err != nil {
		t.Fatalf("CreateResponse: %v", err)
	}
	if len(response.Output) != 1 || requestCount != 1 {
		t.Fatalf("response=%#v requests=%d", response, requestCount)
	}
}

func TestCreateResponseReturnsHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, `{"error":"invalid key"}`)
	}))
	defer server.Close()

	client := newClient("test-key", server.URL+"/responses", server.Client())
	input, err := NewResponseInput("hello")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateResponse(context.Background(), model.ModelRequest{Input: input}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("error = %v, want HTTP 401", err)
	}
}
