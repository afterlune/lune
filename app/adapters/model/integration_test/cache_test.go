package core_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/adapters/model/anthropic"
	"github.com/afterlune/lune/app/adapters/model/chatcompletions"
	"github.com/afterlune/lune/app/adapters/model/gemini"
	"github.com/afterlune/lune/app/adapters/model/responses"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type cacheTransport func(*http.Request) (*http.Response, error)

func (f cacheTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCacheWireContract(t *testing.T) {
	key := model.PromptCacheCapabilities{Key: true, AppendOnlyTools: true}
	account := key
	account.SessionAffinity = true
	for _, tc := range []struct {
		name, base string
		adapter    func(*http.Client) model.ProtocolAdapter
		want       model.PromptCacheCapabilities
	}{
		{"responses", "https://API.OPENAI.COM:443/v1", responses.Adapter, key},
		{"chatgpt", "https://account.example.test", nil, account},
		{"compatible", "https://api.openai.com.example.test", responses.Adapter, model.PromptCacheCapabilities{}},
		{"messages", "https://API.ANTHROPIC.COM:443", anthropic.Adapter, model.PromptCacheCapabilities{SharedPrefix: true}},
		{"messages-proxy", "https://api.anthropic.com.example.test", anthropic.Adapter, model.PromptCacheCapabilities{}},
		{"messages-port", "https://api.anthropic.com:8443", anthropic.Adapter, model.PromptCacheCapabilities{}},
		{"messages-http", "http://api.anthropic.com", anthropic.Adapter, model.PromptCacheCapabilities{}},
		{"chat", "https://api.openai.com/v1", chatcompletions.Adapter, model.PromptCacheCapabilities{}},
		{"gemini", gemini.DefaultBaseURL, gemini.Adapter, model.PromptCacheCapabilities{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			client := &http.Client{Transport: cacheTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				defer r.Body.Close()
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				var body map[string]json.RawMessage
				if err := json.Unmarshal(raw, &body); err != nil {
					return nil, err
				}
				if (string(body["prompt_cache_key"]) == `"stable"`) != tc.want.Key || (len(body["prompt_cache_key"]) > 0) != tc.want.Key {
					t.Error("incorrect cache key")
				}
				if (string(body["cache_control"]) == `{"type":"ephemeral"}`) != tc.want.SharedPrefix || strings.Contains(string(raw), `"cache_control"`) != tc.want.SharedPrefix {
					t.Error("incorrect cache control")
				}
				for name, value := range map[string]string{"session-id": "stable", "thread-id": "thread", "x-client-request-id": "thread", "x-codex-turn-state": "route"} {
					if !tc.want.SessionAffinity {
						value = ""
					}
					if r.Header.Get(name) != value {
						t.Errorf("unexpected %s", name)
					}
				}
				if tc.want.AppendOnlyTools && (len(body["instructions"]) > 0 || !strings.Contains(string(body["input"]), `"role":"developer"`)) {
					t.Error("model override did not move fixed instructions into input")
				}
				// Reject the first request. No protocol may retry with a different shape.
				return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})}
			var provider model.Provider
			if tc.adapter == nil {
				provider = responses.NewChatGPT("account", "", tc.base, client)
			} else {
				var err error
				provider, err = tc.adapter(client).NewProvider("alias", model.ProviderConfig{BaseURL: tc.base, APIKey: t.Name()})
				if err != nil {
					t.Fatal(err)
				}
			}
			var caps model.PromptCacheCapabilities
			if c, ok := provider.(model.PromptCacheProvider); ok {
				caps = c.PromptCacheCapabilities(model.ModelProfile{Model: "gpt-6"})
			}
			if caps != tc.want {
				t.Fatalf("cache capabilities = %+v", caps)
			}
			req := model.ModelRequest{Model: "gpt-6", Instructions: "fixed", Input: model.NewResponseInputText("hello"),
				PromptCache: &model.PromptCacheHint{Key: "stable", ThreadID: "thread", TurnState: "route", PrefixItems: 1}}
			profile := model.ModelProfile{Model: "gpt-5.5", MaxOutputTokens: 1024}
			_, plainErr := provider.CreateResponse(t.Context(), req, profile)
			_, streamErr := provider.StreamResponse(t.Context(), req, profile, nil)
			if calls != 2 || plainErr == nil || streamErr == nil {
				t.Fatalf("calls %d, JSON %v, SSE %v", calls, plainErr, streamErr)
			}
		})
	}
}

func TestCacheCapabilitiesFollowModelOverrideAndReload(t *testing.T) {
	var requests []map[string]json.RawMessage
	client := &http.Client{Transport: cacheTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		requests = append(requests, body)
		reply := `{"id":"response","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`
		if r.Header.Get("Accept") == "text/event-stream" {
			reply = `data: {"type":"response.completed","response":` + reply + "}\n\n"
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})}
	project := core.DefaultProjectConfig()
	project.Models = model.Config{
		Providers: map[string]model.ProviderConfig{"alias": {Protocol: responses.Protocol, BaseURL: "https://api.openai.com/v1"}},
		Profiles:  map[string]model.ModelProfile{"main": {Provider: "alias", Model: "gpt-5.5"}}, DefaultProfile: "main",
	}
	ctx := t.Context()
	host, err := core.New(core.Config{
		Workspace: t.TempDir(), ProjectConfig: &project, ProtocolAdapters: []model.ProtocolAdapter{responses.Adapter(client)},
		Tools: []tool.Registration{{Tool: &hostTool{name: "read_file"}, Metadata: tool.Metadata{
			Category: tool.Category{Name: "files", Description: "Files"}, PermissionClass: tool.PermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true,
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close(ctx)
	session, err := host.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	input, err := core.NewTaskInput("hello")
	if err != nil {
		t.Fatal(err)
	}
	run := func(override string) {
		t.Helper()
		result, err := host.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Model: override, Input: input})
		if err != nil || result.Status != core.TaskCompleted {
			t.Fatalf("task status %s, err %v", result.Status, err)
		}
	}
	run("")
	run("gpt-6")
	project.Models.Providers = map[string]model.ProviderConfig{"alias": {Protocol: responses.Protocol, BaseURL: "https://proxy.example.test/v1"}}
	if _, err := host.ReloadProjectConfig(ctx, project, ""); err != nil {
		t.Fatal(err)
	}
	run("gpt-6")
	if len(requests) != 3 {
		t.Fatalf("requests = %d", len(requests))
	}
	key := string(requests[0]["prompt_cache_key"])
	if key == "" || string(requests[1]["prompt_cache_key"]) != key || len(requests[2]["prompt_cache_key"]) != 0 {
		t.Fatal("cache key changed within a session or leaked to a reconfigured endpoint")
	}
	for i, request := range requests {
		if (string(request["tool_choice"]) == `"auto"`) != (i == 1) {
			t.Errorf("request %d: unexpected tool choice %s", i+1, request["tool_choice"])
		}
	}
}
