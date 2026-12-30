package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	projectconfig "github.com/afterlune/lune/app/internal/host/internal/config"
	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/transport"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func compactionTestConfig(serverURL string) projectconfig.ProjectConfig {
	return projectSettingsForTest(
		map[string]modelruntime.ProviderConfig{"vendor": {Protocol: "responses", BaseURL: serverURL, APIKey: "key"}},
		map[string]publicmodel.ModelProfile{"main": {Provider: "vendor", Model: "test-model"}},
		"main", projectconfig.RuntimeConfig{ContextWindow: 100000, AutoCompact: true, AutoCompactThreshold: 0.8},
	)
}

func TestAutomaticCompactionUsesStoredMeasuredInput(t *testing.T) {
	var requests int
	var sawSummary bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var request publicmodel.ModelRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if len(request.ContextManagement) > 0 || strings.HasSuffix(r.URL.Path, "/compact") {
			t.Errorf("third-party server compaction requested on %s", r.URL.Path)
		}
		encoded, _ := json.Marshal(request.Input)
		if strings.Contains(string(encoded), "handoff summary") {
			sawSummary = true
		}
		response := &publicmodel.ModelResponse{
			ID: "resp", Object: "response", Status: "completed", Model: request.Model,
			Output: []publicmodel.ResponseOutputItem{publicmodel.OutputMessage{Role: publicmodel.RoleAssistant,
				Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: "done"}}}},
			Usage: publicmodel.ResponseUsage{InputTokens: 90000, OutputTokens: 1, TotalTokens: 90001},
		}
		if !request.Stream {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(response)
			return
		}
		if err := writeCompletedSSE(w, response); err != nil {
			t.Errorf("write SSE: %v", err)
		}
	}))
	defer server.Close()

	workspace, stateDir := t.TempDir(), t.TempDir()
	cfg := compactionTestConfig(server.URL)
	provider := cfg.Models.Providers["vendor"]
	provider.ServerCompaction = true
	cfg.Models.Providers["vendor"] = provider
	writeProjectSettingsConfig(t, workspace, cfg)
	client := openLocalCompactionOnlyCore(t, workspace, stateDir)
	defer client.Close(context.Background())
	session, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	events := subscribeTestEvents(t, client, session.ID)
	for _, input := range []string{"first turn", "second turn"} {
		if _, err := client.RunTask(context.Background(), TaskRequest{SessionID: session.ID, Input: mustSettingsTaskInput(t, input)}); err != nil {
			t.Fatalf("RunTask %q: %v", input, err)
		}
		for {
			if event := <-events; event.Kind == EventTaskFinished {
				break
			}
		}
	}
	if requests < 3 || !sawSummary {
		t.Fatalf("measured pressure did not compact: requests=%d summary=%v", requests, sawSummary)
	}
}

func TestCoreCompactReturnsResultAndEmitsEvents(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/compact") {
			t.Errorf("unexpected compact endpoint %s", r.URL.Path)
		}
		var request publicmodel.ModelRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if request.Stream {
			_ = writeCompletedSSE(w, &publicmodel.ModelResponse{Status: "completed", Model: request.Model,
				Output: []publicmodel.ResponseOutputItem{publicmodel.OutputMessage{Role: publicmodel.RoleAssistant,
					Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: "summary of older work"}}}},
				Usage: publicmodel.ResponseUsage{InputTokens: 40, OutputTokens: 4, TotalTokens: 44}})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&publicmodel.ModelResponse{Status: "completed", Model: request.Model,
			Output: []publicmodel.ResponseOutputItem{publicmodel.OutputMessage{Role: publicmodel.RoleAssistant,
				Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: "summary of older work"}}}},
			Usage: publicmodel.ResponseUsage{InputTokens: 40, OutputTokens: 4, TotalTokens: 44}})
	}))
	defer server.Close()

	workspace, stateDir := t.TempDir(), t.TempDir()
	cfg := compactionTestConfig(server.URL)
	provider := cfg.Models.Providers["vendor"]
	provider.ServerCompaction = true
	cfg.Models.Providers["vendor"] = provider
	writeProjectSettingsConfig(t, workspace, cfg)
	client := openLocalCompactionOnlyCore(t, workspace, stateDir)
	defer client.Close(context.Background())

	history := publicmodel.NewResponseInputItems(
		publicmodel.InputMessage{Role: publicmodel.RoleUser, Content: publicmodel.NewMessageText("old request")},
		publicmodel.InputMessage{Role: publicmodel.RoleAssistant, Content: publicmodel.NewMessageText(strings.Repeat("detail.", 600))},
		publicmodel.InputMessage{Role: publicmodel.RoleUser, Content: publicmodel.NewMessageText("recent request")},
		publicmodel.InputMessage{Role: publicmodel.RoleAssistant, Content: publicmodel.NewMessageText("recent answer")},
	)
	encoded, err := json.Marshal(history)
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.CreateSession(context.Background(), encoded)
	if err != nil {
		t.Fatal(err)
	}
	events := subscribeTestEvents(t, client, session.ID)
	result, err := client.Compact(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !result.Compacted || result.Turns == 0 || result.Before <= 0 || result.After <= 0 {
		t.Fatalf("compaction result = %#v", result)
	}
	var started, completed bool
	for {
		select {
		case event := <-events:
			if event.Kind == EventContextCompaction && event.Compaction != nil && event.Compaction.Reason == "manual" {
				started = started || event.Compaction.Stage == "started"
				completed = completed || event.Compaction.Stage == "completed"
			}
			if started && completed {
				goto done
			}
		case <-time.After(2 * time.Second):
			goto done
		}
	}
done:
	if !started || !completed {
		t.Fatalf("manual compaction events = started:%v completed:%v", started, completed)
	}
}

type httpTestResponsesProvider struct {
	name    string
	baseURL string
	client  *http.Client
}

func (p httpTestResponsesProvider) Name() string { return p.name }

func (p httpTestResponsesProvider) post(ctx context.Context, path string, req publicmodel.ModelRequest) (*publicmodel.ModelResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+path, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
			return nil, publicmodel.ErrCompactionUnsupported
		}
		return nil, modeltransport.TransportError(fmt.Errorf("%s status %d", p.name, resp.StatusCode))
	}
	var out publicmodel.ModelResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (p httpTestResponsesProvider) CreateResponse(ctx context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return p.post(ctx, "/responses", req)
}

func (p httpTestResponsesProvider) StreamResponse(ctx context.Context, req publicmodel.ModelRequest, prof publicmodel.ModelProfile, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	reply, err := p.CreateResponse(ctx, req, prof)
	if err == nil && emit != nil {
		err = emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: reply})
	}
	return reply, err
}

func (p httpTestResponsesProvider) CompactResponse(ctx context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return p.post(ctx, "/responses/compact", req)
}

// Explicitly opt the local test server into the authenticated Responses contract.
func openRemoteCompactionCore(t *testing.T, workspace, stateDir string) *Core {
	t.Helper()
	cfg := testProtocolConfig(Config{Workspace: workspace, StateDir: stateDir, ProjectConfig: loadRuntimeTestProject(t, workspace)})
	for i := range cfg.ProtocolAdapters {
		if cfg.ProtocolAdapters[i].Protocol == "responses" {
			cfg.ProtocolAdapters[i].NewProvider = func(name string, p publicmodel.ProviderConfig) (publicmodel.Provider, error) {
				return stubProtocolProvider{name: name, protocol: "responses", baseURL: p.BaseURL}, nil
			}
		}
	}
	client, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close(context.Background()) })
	return client
}

func openLocalCompactionOnlyCore(t *testing.T, workspace, stateDir string) *Core {
	t.Helper()
	cfg := testProtocolConfig(Config{Workspace: workspace, StateDir: stateDir, ProjectConfig: loadRuntimeTestProject(t, workspace)})
	for i := range cfg.ProtocolAdapters {
		if cfg.ProtocolAdapters[i].Protocol == "responses" {
			cfg.ProtocolAdapters[i].NewProvider = func(name string, p publicmodel.ProviderConfig) (publicmodel.Provider, error) {
				return stubProtocolProvider{name: name, protocol: "responses", baseURL: p.BaseURL, localCompactionOnly: true}, nil
			}
		}
	}
	client, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close(context.Background()) })
	return client
}

func TestCoreManualCompactUsesResponsesCompactEndpoint(t *testing.T) {
	var compactRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/responses/compact" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		compactRequests++
		var request publicmodel.ModelRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode compact request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if !strings.Contains(string(mustJSON(t, request.Input)), "latest request") {
			t.Errorf("compact request = %#v", request)
		}
		_, _ = fmt.Fprint(w, `{"id":"compact-response","object":"response.compaction","status":"completed","model":"test-model","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"retained compacted content"}]},{"type":"compaction","id":"cmp-1","encrypted_content":"opaque-server-state","created_by":"responses.compact"}],"usage":{"input_tokens":200,"output_tokens":12,"total_tokens":212}}`)
	}))
	defer server.Close()

	workspace, stateDir := t.TempDir(), t.TempDir()
	config := projectSettingsForTest(
		map[string]modelruntime.ProviderConfig{"vendor": {Protocol: "responses", BaseURL: server.URL, APIKey: "key", ServerCompaction: true}},
		map[string]publicmodel.ModelProfile{"main": {Provider: "vendor", Model: "test-model"}},
		"main", projectconfig.RuntimeConfig{ContextWindow: 100000, AutoCompact: true, AutoCompactThreshold: 0.8},
	)
	writeProjectSettingsConfig(t, workspace, config)
	client := openRemoteCompactionCore(t, workspace, stateDir)
	defer client.Close(context.Background())
	history, err := json.Marshal(publicmodel.NewResponseInputItems(
		publicmodel.InputMessage{Role: publicmodel.RoleUser, Content: publicmodel.NewMessageText("first request")},
		publicmodel.InputMessage{Role: publicmodel.RoleAssistant, Content: publicmodel.NewMessageText(strings.Repeat("first answer ", 100))},
		publicmodel.InputMessage{Role: publicmodel.RoleUser, Content: publicmodel.NewMessageText("latest request")},
	))
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.CreateSession(context.Background(), history)
	if err != nil {
		t.Fatal(err)
	}
	events := subscribeTestEvents(t, client, session.ID)
	result, err := client.Compact(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if compactRequests != 1 || result.Backend != "server" || !result.Compacted {
		t.Fatalf("compact requests=%d, result=%#v", compactRequests, result)
	}
	saved, err := client.GetSession(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.UsageRequests) != 1 {
		t.Fatalf("compaction usage records: %d", len(saved.UsageRequests))
	}
	if saved.UsageRequests[0].ExecutionID == "" || saved.UsageRequests[0].TaskID == "" || saved.TaskUsage.ExecutionID != saved.UsageRequests[0].ExecutionID {
		t.Fatal("manual compaction has no stable execution identity")
	}
	if saved.UsageRequests[0].Purpose != UsagePurposeCompaction {
		t.Errorf("server compaction usage count=%d purpose=%q input=%d", len(saved.UsageRequests), saved.UsageRequests[0].Purpose, saved.UsageRequests[0].Usage.InputTokens)
	}
	if !strings.Contains(string(saved.ModelContext), "opaque-server-state") || strings.Contains(string(saved.History), "opaque-server-state") {
		t.Fatalf("server compaction state was not isolated: context=%s history=%s", saved.ModelContext, saved.History)
	}
	var started, completed bool
	for {
		select {
		case event := <-events:
			if event.Kind == EventContextCompaction && event.Compaction != nil {
				started = started || event.Compaction.Stage == "started" && event.Compaction.Backend == "server"
				completed = completed || event.Compaction.Stage == "completed" && event.Compaction.Backend == "server"
			}
			if started && completed {
				return
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("server compaction events missing: started=%v completed=%v", started, completed)
		}
	}
}

func TestCoreManualCompactFallsBackWhenStandaloneEndpointIsUnsupported(t *testing.T) {
	var compactRequests, summaryRequests int
	oldDetails := strings.Repeat("earlier verified project requirement ", 5000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/responses/compact":
			compactRequests++
			http.NotFound(w, r)
		case "/responses":
			summaryRequests++
			var request publicmodel.ModelRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode local summary request: %v", err)
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			if !strings.Contains(string(mustJSON(t, request.Input)), "handoff summary") || !strings.Contains(string(mustJSON(t, request.Input)), oldDetails) {
				t.Error("local fallback did not summarize the original context")
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(&publicmodel.ModelResponse{
				ID: "local-summary", Object: "response", Status: "completed", Model: request.Model,
				Output: []publicmodel.ResponseOutputItem{publicmodel.OutputMessage{Role: publicmodel.RoleAssistant,
					Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: "Earlier requirements remain in force."}}}},
				Usage: publicmodel.ResponseUsage{InputTokens: 18000, OutputTokens: 10, TotalTokens: 18010},
			})
		default:
			t.Errorf("unexpected request path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	workspace, stateDir := t.TempDir(), t.TempDir()
	config := projectSettingsForTest(
		map[string]modelruntime.ProviderConfig{"vendor": {Protocol: "responses", BaseURL: server.URL, APIKey: "key", ServerCompaction: true}},
		map[string]publicmodel.ModelProfile{"main": {Provider: "vendor", Model: "test-model"}},
		"main", projectconfig.RuntimeConfig{ContextWindow: 100000, AutoCompact: true, AutoCompactThreshold: 0.8},
	)
	writeProjectSettingsConfig(t, workspace, config)
	client := openRemoteCompactionCore(t, workspace, stateDir)
	defer client.Close(context.Background())
	history, err := json.Marshal(publicmodel.NewResponseInputItems(
		publicmodel.InputMessage{Role: publicmodel.RoleUser, Content: publicmodel.NewMessageText("first request")},
		publicmodel.InputMessage{Role: publicmodel.RoleAssistant, Content: publicmodel.NewMessageText(oldDetails)},
		publicmodel.InputMessage{Role: publicmodel.RoleUser, Content: publicmodel.NewMessageText("latest request")},
	))
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.CreateSession(context.Background(), history)
	if err != nil {
		t.Fatal(err)
	}
	events := subscribeTestEvents(t, client, session.ID)
	result, err := client.Compact(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if compactRequests != 1 || summaryRequests != 1 || result.Backend != "local" || result.Fallback == "" || !result.Compacted {
		t.Fatalf("compact requests=%d summary requests=%d result=%#v", compactRequests, summaryRequests, result)
	}
	if !strings.Contains(result.FallbackReason, "provider compaction is unsupported") {
		t.Fatalf("fallback reason = %q, want the server endpoint rejection", result.FallbackReason)
	}
	var fallback, completed bool
	for {
		select {
		case event := <-events:
			if event.Kind == EventContextCompaction && event.Compaction != nil {
				fallback = fallback || event.Compaction.Stage == "fallback" && event.Compaction.Backend == "server"
				completed = completed || event.Compaction.Stage == "completed" && event.Compaction.Backend == "local"
			}
			if fallback && completed {
				return
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("fallback compaction events missing: fallback=%v completed=%v", fallback, completed)
		}
	}
}

func TestManualCompactPreservesStoredContextOnSkipOrFailure(t *testing.T) {
	ctx := context.Background()
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("")}}
	client := newProgrammaticCore(t, provider)
	for _, turns := range []int{1, 2} {
		items := []publicmodel.InputItem{publicmodel.InputMessage{Role: publicmodel.RoleUser, Content: publicmodel.NewMessageText("original")}}
		if turns == 2 {
			items = append(items, publicmodel.InputMessage{Role: publicmodel.RoleAssistant, Content: publicmodel.NewMessageText(strings.Repeat("detail ", 600))}, publicmodel.InputMessage{Role: publicmodel.RoleUser, Content: publicmodel.NewMessageText("latest")})
		}
		before, err := client.CreateSession(ctx, mustJSON(t, publicmodel.NewResponseInputItems(items...)))
		if err != nil {
			t.Fatal(err)
		}
		result, err := client.Compact(ctx, before.ID)
		if result.Compacted || (turns == 1 && err != nil) || (turns == 2 && (err == nil || publicmodel.CompactionFailureReason(err) != "model returned an empty summary")) {
			t.Fatalf("turns=%d result=%v err=%v", turns, result, err)
		}
		after, err := client.getSession(ctx, before.ID)
		if err != nil {
			t.Fatal(err)
		}
		if string(before.History) != string(after.History) || string(before.ModelContext) != string(after.ModelContext) || string(before.AgentContext) != string(after.AgentContext) || before.ModelContextKey != after.ModelContextKey {
			t.Fatalf("turns=%d changed stored context", turns)
		}
	}
	if len(provider.seenRequests) != 1 {
		t.Fatalf("summary requests=%d", len(provider.seenRequests))
	}
}

func TestWorkingContextAcrossProfiles(t *testing.T) {
	full := publicmodel.NewResponseInputText("original")
	summary := publicmodel.InputMessage{Role: publicmodel.RoleAssistant, Content: publicmodel.NewMessageText("Earlier conversation summary:\nkeep this")}
	history := publicmodel.NewResponseInputItems(summary, publicmodel.InputReasoning{ID: "private"}, publicmodel.InputFunctionCall{ID: "provider", CallID: "a", Name: "example", Arguments: "{}"}, publicmodel.InputFunctionCallOutput{CallID: "a", Output: publicmodel.NewToolOutputText("ok")}, publicmodel.InputMessage{Role: publicmodel.RoleUser, Content: publicmodel.NewMessageText("recent")})
	data, err := json.Marshal(history)
	if err != nil {
		t.Fatal(err)
	}
	saved := Session{ModelContextKey: "ds", ModelContext: data}
	got, err := workingContext(saved, "gpt", full)
	if err != nil || len(got.Items) != 4 || got.Items[1].(publicmodel.InputFunctionCall).ID != "" || got.Items[2].(publicmodel.InputFunctionCallOutput).CallID != "a" {
		t.Fatalf("portable context: %v %v", got, err)
	}
	same, err := workingContext(saved, "ds", full)
	if err != nil || len(same.Items) != 5 {
		t.Fatal("lost provider state")
	}
	got, err = workingContext(Session{}, "gpt", full)
	if err != nil || got != full {
		t.Fatal("rewound session reused context")
	}
}

func TestCompactionAndRewindInvalidateMeasurementAcrossRestart(t *testing.T) {
	for _, change := range []string{"compact", "rewind", "unchanged"} {
		t.Run(change, func(t *testing.T) {
			var summaries int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req publicmodel.ModelRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				input, _ := json.Marshal(req.Input)
				n := int64(90000)
				if strings.Contains(string(input), "handoff summary") {
					summaries++
					n = 50
				}
				resp := &publicmodel.ModelResponse{Status: "completed", Model: req.Model, Output: []publicmodel.ResponseOutputItem{
					publicmodel.OutputMessage{Role: publicmodel.RoleAssistant, Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: "ok"}}},
				}, Usage: publicmodel.ResponseUsage{InputTokens: n, OutputTokens: 1, TotalTokens: n + 1}}
				if req.Stream {
					_ = writeCompletedSSE(w, resp)
				} else {
					_ = json.NewEncoder(w).Encode(resp)
				}
			}))
			defer server.Close()
			workspace, stateDir := t.TempDir(), t.TempDir()
			writeProjectSettingsConfig(t, workspace, compactionTestConfig(server.URL))
			client := openLocalCompactionOnlyCore(t, workspace, stateDir)
			defer func() { _ = client.Close(context.Background()) }()
			history, _ := json.Marshal(publicmodel.NewResponseInputItems(
				publicmodel.InputMessage{Role: publicmodel.RoleUser, Content: publicmodel.NewMessageText("old")},
				publicmodel.InputMessage{Role: publicmodel.RoleAssistant, Content: publicmodel.NewMessageText(strings.Repeat("detail ", 1500))}))
			s, err := client.CreateSession(t.Context(), history)
			if err != nil {
				t.Fatal(err)
			}
			run := func(text string) {
				result, err := client.RunTask(t.Context(), TaskRequest{SessionID: s.ID, Input: mustSettingsTaskInput(t, text)})
				if err != nil || result.Status != TaskCompleted {
					t.Fatal(result.Status, err)
				}
			}
			run("original")
			switch change {
			case "compact":
				if result, err := client.Compact(t.Context(), s.ID); err != nil || !result.Compacted {
					t.Fatal("manual compaction", err)
				}
			case "rewind":
				if _, err := client.RewindSession(t.Context(), s.ID, 1); err != nil {
					t.Fatal(err)
				}
			}
			if err := client.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			client = openLocalCompactionOnlyCore(t, workspace, stateDir)
			run("continue")
			want := 1
			if change == "rewind" {
				want = 0
			}
			if summaries != want {
				t.Fatalf("summaries=%d, want %d", summaries, want)
			}
		})
	}
}

func TestServerCompactionRejectsPartialCheckpoint(t *testing.T) {
	req := publicmodel.ModelRequest{Input: publicmodel.NewResponseInputText("work")}
	checkpoint := publicmodel.OutputCompaction{EncryptedContent: "checkpoint"}
	for _, response := range []*publicmodel.ModelResponse{
		{Output: []publicmodel.ResponseOutputItem{checkpoint}, IncompleteDetails: &publicmodel.IncompleteDetails{Reason: "max_output_tokens"}},
		{Output: []publicmodel.ResponseOutputItem{checkpoint, publicmodel.OutputMessage{Status: "incomplete"}}},
		{Output: []publicmodel.ResponseOutputItem{publicmodel.OutputCompaction{}}},
	} {
		if _, err := contextengine.Replacement(req, "responses", response); err == nil {
			t.Fatal("accepted incomplete checkpoint")
		}
	}
}
