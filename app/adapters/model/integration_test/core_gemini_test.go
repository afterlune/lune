package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/model/gemini"
	runtime "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type portableProvider struct {
	request atomic.Pointer[model.ModelRequest]
}

func (*portableProvider) Name() string { return "portable" }

func (p *portableProvider) CreateResponse(_ context.Context, request model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	p.request.Store(&request)
	return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{
		model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: "portable reply"}}},
	}}, nil
}

func (p *portableProvider) StreamResponse(ctx context.Context, req model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	reply, err := p.CreateResponse(ctx, req, profile)
	if err == nil && emit != nil {
		err = emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: reply})
	}
	return reply, err
}

type geminiWaitTool struct{}

func (geminiWaitTool) Definition() tool.Definition {
	return tool.Definition{
		Name: "ask_user", Description: "Suspend waiting for user input.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"question":{"type":"string"}},"additionalProperties":false}`),
	}
}

func (geminiWaitTool) Run(context.Context, json.RawMessage) tool.Result {
	return tool.Result{Err: &tool.SuspendError{
		WaitID: "gemini-wait-1", Kind: "user_question", Reason: "waiting for user", PauseTurn: true,
	}}
}

func TestGeminiRecoversSignedCallsAndKeepsPublicHistoryPortable(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		data, err := io.ReadAll(req.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var parts string
		switch requests.Add(1) {
		case 1:
			parts = `[{"functionCall":{"name":"host_echo","args":{}},"thoughtSignature":"signed-echo"}]`
		case 2:
			if !strings.Contains(string(data), `"thoughtSignature":"signed-echo"`) || !strings.Contains(string(data), `"output":"host tool result"`) {
				t.Errorf("second request lacks signed call or its result")
			}
			parts = `[{"functionCall":{"name":"ask_user","args":{"question":"Continue?"}},"thoughtSignature":"signed-question"}]`
		case 3:
			if !strings.Contains(string(data), `"thoughtSignature":"signed-echo"`) || !strings.Contains(string(data), `"thoughtSignature":"signed-question"`) || !strings.Contains(string(data), `"functionResponse":{"name":"ask_user"`) {
				t.Errorf("recovered request lacks signed calls or the answer")
			}
			parts = `[{"text":"Gemini finished","thoughtSignature":"signed-text"}]`
		default:
			t.Error("unexpected Gemini request")
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		reply := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":%s},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`, parts)
		if req.URL.Query().Get("alt") == "sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: %s\n\n", reply)
		} else {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, reply)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	portable := &portableProvider{}
	echo := &hostTool{name: "host_echo"}
	config := runtime.Config{
		Workspace: t.TempDir(), StateDir: t.TempDir(),
		SessionStore:     memory.NewSessionStore(),
		ProtocolAdapters: []model.ProtocolAdapter{gemini.Adapter(server.Client())},
		ModelProviders:   map[string]model.Provider{"portable": portable},
		ModelConfig: &model.Config{
			Providers: map[string]model.ProviderConfig{"google": {Protocol: gemini.Protocol, BaseURL: server.URL, APIKey: "test"}},
			Profiles: map[string]model.ModelProfile{
				"gemini":   {Provider: "google", Model: "gemini-test"},
				"portable": {Provider: "portable", Model: "test"},
			},
			DefaultProfile: "gemini",
		},
		Tools: []tool.Registration{
			{Tool: echo, Metadata: tool.Metadata{
				Category: tool.Category{Name: "host", Description: "Host tools"}, PermissionClass: tool.PermissionNetwork, AlwaysVisible: true,
			}},
			{Tool: geminiWaitTool{}, Metadata: tool.Metadata{
				Category: tool.Category{Name: "host", Description: "Host tools"}, PermissionClass: tool.PermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true,
			}},
		},
	}
	core, err := runtime.New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close(context.Background())
	session, err := core.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	sessionRuntime, err := core.OpenSessionRuntime(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := sessionRuntime.SubscribeEvents(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	input, err := runtime.NewTaskInput("use tools")
	if err != nil {
		t.Fatal(err)
	}
	submission, err := sessionRuntime.SubmitTurn(ctx, runtime.TurnRequest{Input: input, PermissionMode: runtime.PermissionWorkspace}, runtime.StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	var approved bool
	for event := range events {
		raw, marshalErr := json.Marshal(event)
		if marshalErr != nil || strings.Contains(string(raw), "signed-") {
			t.Fatal("live event carries native state")
		}
		if event.Kind == runtime.EventApprovalRequired && event.Approval != nil {
			if echo.calls.Load() != 0 {
				t.Fatal("tool ran before approval")
			}
			if err := sessionRuntime.ResolveApprovalDecision(ctx, event.Approval.ID, tool.ApprovalAllowOnce); err != nil {
				t.Fatal(err)
			}
			approved = true
		}
		if event.Kind == runtime.EventTaskFinished {
			break
		}
	}
	paused, err := sessionRuntime.WaitTurn(ctx, submission.ExecutionID)
	if err != nil || paused.Status != runtime.TaskPaused || !approved || echo.calls.Load() != 1 {
		t.Fatalf("expected paused execution after one approved call, got %q approved=%t calls=%d error=%v", paused.Status, approved, echo.calls.Load(), err)
	}
	if err := sessionRuntime.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := core.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	reopened, err := runtime.New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	recovered, err := reopened.OpenSessionRuntime(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close(context.Background())
	pending, err := recovered.PendingRequests(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var wait *runtime.ExternalWaitInfo
	for _, request := range pending {
		if request.ExternalWait != nil {
			wait = request.ExternalWait
			break
		}
	}
	if wait == nil {
		t.Fatal("reopened execution lost the pending wait")
	}
	err = recovered.CompleteExternalWaitWithPermissionLimit(ctx, wait.ID, runtime.ExternalWaitResult{
		Output: "Yes",
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	result, err := recovered.WaitTurn(ctx, submission.ExecutionID)
	if err != nil || result.Status != runtime.TaskCompleted || echo.calls.Load() != 1 || requests.Load() != 3 {
		t.Fatalf("recovered status=%q echo calls=%d model requests=%d error=%v", result.Status, echo.calls.Load(), requests.Load(), err)
	}
	after, err := reopened.GetSession(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(result.Response), "signed-") || strings.Contains(string(after.History), "signed-") || len(after.ModelContext) != 0 {
		t.Fatal("public session or result exposed native continuation")
	}
	replay, err := recovered.RecentRuntimeEvents(ctx, 200)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(replay)
	if err != nil || strings.Contains(string(payload), "signed-") {
		t.Fatal("event replay carried native continuation")
	}

	if err := reopened.SetSessionSettings(ctx, session.ID, runtime.SessionSettings{ModelProfile: "portable"}); err != nil {
		t.Fatal(err)
	}
	result, err = reopened.RunTask(ctx, runtime.TaskRequest{SessionID: session.ID, Input: input})
	if err != nil || result.Status != runtime.TaskCompleted {
		t.Fatalf("portable provider after switch: %q %v", result.Status, err)
	}
	payload, err = json.Marshal(portable.request.Load())
	if err != nil || strings.Contains(string(payload), "signed-") || !strings.Contains(string(payload), "Gemini finished") {
		t.Fatal("portable provider did not receive only portable history")
	}
}
