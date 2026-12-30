package rpcserver

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/extensions/workflow/askuser"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	"github.com/afterlune/lune/app/extensions/workflow/plan"
	"github.com/afterlune/lune/app/internal/bootstrap"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
)

func TestDesktopSessionActions(t *testing.T) {
	provider := &rpcBarrierProvider{tools: make(chan []model.ResponseTool, 1), entered: make(chan struct{}, 4), release: make(chan struct{}, 4), cancelled: make(chan struct{}, 4)}
	runtimeCore, err := bootstrap.New(bootstrap.Config{Config: core.Config{
		Workspace: t.TempDir(), StateDir: t.TempDir(),
		ModelConfig: &model.Config{
			Providers: map[string]model.ProviderConfig{"fixture": {Protocol: "responses"}},
			Profiles: map[string]model.ModelProfile{
				"fixture": {Provider: "fixture", Model: "fixture-model"},
				"vision":  {Provider: "fixture", Model: "fixture-model", SupportsInputImages: true},
			},
			DefaultProfile: "fixture",
		},
		ModelProviders: map[string]model.Provider{"fixture": provider},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtimeCore.Close(context.Background()) })
	service, err := NewWithOptions(runtimeCore.Core, "test-token", ServerOptions{MCP: runtimeCore, Commands: runtimeCore})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(service)
	t.Cleanup(server.Close)
	first := dialTestRPC(t, server.URL, "test-token", server.Certificate())
	second := dialTestRPC(t, server.URL, "test-token", server.Certificate())
	t.Cleanup(first.close)
	t.Cleanup(second.close)

	var original sessionSummary
	decodeResult(t, first.call(t, "session.create", map[string]any{"history": []map[string]string{
		{"type": "message", "role": "user", "content": "Earlier searchable conversation"},
	}}), &original)
	id := original.ID
	var paged sessionSummary
	history := make([]map[string]string, 201)
	for i := range history {
		history[i] = map[string]string{"type": "message", "role": "user", "content": "identical"}
	}
	decodeResult(t, first.call(t, "session.create", map[string]any{"history": history}), &paged)
	var full viewPage
	decodeResult(t, first.call(t, "session.view", map[string]any{"sessionId": paged.ID}), &full)
	if !full.Done || full.NextOffset != len(history) || len(full.Entries) != len(history) ||
		full.Entries[0].ID == full.Entries[1].ID || full.State == nil || full.State.Task.Status != core.TaskIdle || full.Revision == "" {
		t.Fatal("expected a complete single page with distinct identities")
	}
	if reply := first.call(t, "session.view", map[string]any{"sessionId": paged.ID, "offset": 1, "revision": "stale"}); reply.Error == nil {
		t.Fatal("accepted stale revision")
	}
	checkSubscriptionView(t, first, second, paged.ID, id, len(history))
	if reply := first.call(t, "session.delete", map[string]any{"sessionId": paged.ID}); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	if reply := first.call(t, "runtime.subscribe", map[string]any{"sessionId": id, "subscriptionId": "ambiguous", "fromNow": true, "afterCursor": 1}); reply.Error == nil {
		t.Fatal("accepted both fromNow and afterCursor")
	}
	var source map[string]any
	decodeResult(t, first.call(t, "session.setArchived", map[string]any{"sessionId": id, "archived": true}), &source)
	var results []sessionSummary
	decodeResult(t, second.call(t, "session.search", map[string]any{"query": "SEARCHABLE", "includeArchived": true}), &results)
	if len(results) != 1 || !results[0].Archived || results[0].ID != id {
		t.Fatalf("search = %+v", results)
	}
	decodeResult(t, second.call(t, "session.search", map[string]any{"query": "SEARCHABLE"}), &results)
	if len(results) != 0 {
		t.Fatal("archived conversation appeared in active search")
	}
	var fork sessionSummary
	decodeResult(t, second.call(t, "session.fork", map[string]any{"sessionId": id}), &fork)
	if fork.ID == id {
		t.Fatal("fork reused the session ID")
	}
	var rebound sessionSummary
	decodeResult(t, second.call(t, "session.rebind", map[string]any{"sessionId": id}), &rebound)
	if rebound.ID != id {
		t.Fatalf("session.rebind returned %+v, want session %q", rebound, id)
	}

	var preview struct {
		Digest  string
		Removed int
	}
	decodeResult(t, first.call(t, "session.rewindPreview", map[string]any{"sessionId": id, "turns": 1}), &preview)
	if preview.Removed != 1 {
		t.Fatalf("preview = %+v", preview)
	}
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aFioAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	submit := map[string]any{"sessionId": id, "submissionId": "attachment-turn", "input": "with text", "planMode": true,
		"attachments": []attachment{
			{Name: "notes.md", MediaType: "text/markdown", Data: []byte("local attachment notes")},
			{Name: "pixel.png", MediaType: "image/png", Data: png},
		},
	}
	if rejected := first.call(t, "turn.submit", submit); rejected.Error == nil || !strings.Contains(rejected.Error.Message, "not configured") {
		t.Fatalf("non-vision model rejection = %+v", rejected)
	}
	for _, invalid := range []attachment{
		{Name: "archive.zip", MediaType: "application/zip", Data: []byte("no")},
		{Name: "huge.txt", MediaType: "text/plain", Data: make([]byte, maxAttachmentTextBytes+1)},
		{Name: "spoofed.png", MediaType: "image/png", Data: []byte("not an image")},
	} {
		reply := first.call(t, "turn.submit", map[string]any{"sessionId": id, "submissionId": "bad", "input": "invalid", "attachments": []attachment{invalid}})
		if reply.Error == nil {
			t.Fatalf("accepted invalid %s", invalid.Name)
		}
	}
	decodeResult(t, first.call(t, "session.setSettings", map[string]any{"sessionId": id, "settings": map[string]string{"modelProfile": "vision"}}), &source)
	var active core.TurnSubmission
	decodeResult(t, first.call(t, "turn.submit", submit), &active)
	awaitProviderCalls(t, provider.entered, 1)
	readable := false
	writable := false
	for _, spec := range <-provider.tools {
		if tool, ok := spec.(model.FunctionTool); ok {
			writable = writable || tool.Name == "write_file"
			readable = readable || tool.Name == "read_file"
		}
	}
	if !readable || !writable {
		t.Fatalf("Plan turn did not preserve permission-mode tools (readable=%t, writable=%t)", readable, writable)
	}
	// A repeated request retrieves its receipt even after the user's model changes.
	decodeResult(t, first.call(t, "session.setSettings", map[string]any{"sessionId": id, "settings": map[string]string{"modelProfile": "fixture"}}), &source)

	var retry core.TurnSubmission
	decodeResult(t, second.call(t, "turn.submit", submit), &retry)
	if retry.ExecutionID != active.ExecutionID {
		t.Fatal("retried attachment started another turn")
	}

	var queued core.TurnSubmission
	decodeResult(t, second.call(t, "turn.submit", map[string]any{"sessionId": id, "submissionId": "queued", "input": "queued work", "mode": "queue_input",
		"attachments": []attachment{{Name: "first.md", MediaType: "text/markdown", Data: []byte("unique queued body")}}}), &queued)
	var secondQueued core.TurnSubmission
	decodeResult(t, second.call(t, "turn.submit", map[string]any{"sessionId": id, "submissionId": "queued-2", "input": "second queued work", "mode": "queue_input"}), &secondQueued)
	var replaced struct {
		Submission            core.TurnSubmission `json:"submission"`
		CancelledExecutionIDs []string            `json:"cancelledExecutionIds"`
	}
	var queuedInput core.QueuedInput
	decodeResult(t, second.call(t, "turn.queuedInput", map[string]any{"sessionId": id, "executionId": queued.ExecutionID}), &queuedInput)
	if queuedInput.Input != "queued work" || queuedInput.Version == "" || strings.Join(queuedInput.AttachmentNames, ",") != "first.md" {
		t.Fatal(queuedInput)
	}
	invalid := first.call(t, "turn.replaceQueued", map[string]any{"sessionId": id, "executionId": queued.ExecutionID, "version": queuedInput.Version, "input": "new", "attachments": submit["attachments"]})
	if invalid.Error == nil || !strings.Contains(invalid.Error.Message, "not configured") {
		t.Fatal("replaced input using a different model profile")
	}
	decodeResult(t, second.call(t, "turn.replaceQueued", map[string]any{
		"sessionId": id, "executionId": queued.ExecutionID, "input": "updated queued work", "version": queuedInput.Version,
	}), &replaced)
	if replaced.Submission.ExecutionID != queued.ExecutionID || len(replaced.CancelledExecutionIDs) != 1 || replaced.CancelledExecutionIDs[0] != secondQueued.ExecutionID {
		t.Fatalf("turn.replaceQueued = %+v", replaced)
	}
	var current core.QueuedInput
	getQueued := func() core.QueuedInput {
		var v core.QueuedInput
		resp := first.call(t, "turn.queuedInput", map[string]any{"sessionId": id, "executionId": queued.ExecutionID})
		if strings.Contains(string(resp.Result), "unique queued body") {
			t.Fatal("attachment data leaked into editor preview")
		}
		decodeResult(t, resp, &v)
		return v
	}
	current = getQueued()
	if current.Input != "updated queued work" || current.Version == queuedInput.Version || strings.Join(current.AttachmentNames, ",") != "first.md" {
		t.Fatal(current)
	}
	rows, err := runtimeCore.QueuedTurns(t.Context(), id)
	if err != nil || len(rows) != 2 || !strings.Contains(string(rows[1].Request), "unique queued body") {
		t.Fatal("lost attachment", err)
	}
	decodeResult(t, second.call(t, "turn.submit", map[string]any{"sessionId": id, "submissionId": "late", "input": "keep", "mode": "queue_input"}), &secondQueued)
	if stale := second.call(t, "turn.replaceQueued", map[string]any{"sessionId": id, "executionId": queued.ExecutionID, "input": "stale", "version": queuedInput.Version}); stale.Error == nil || !strings.Contains(string(stale.Error.Data), "queued_input_changed") {
		t.Fatal("stale edit accepted", stale.Error)
	}
	if rows, err := runtimeCore.QueuedTurns(t.Context(), id); err != nil || len(rows) != 3 {
		t.Fatal("stale edit cancelled an unrelated turn", err)
	}
	decodeResult(t, first.call(t, "turn.replaceQueued", map[string]any{"sessionId": id, "executionId": queued.ExecutionID, "input": "", "version": current.Version, "attachments": []attachment{{Name: "other.txt", MediaType: "text/plain", Data: []byte("new attachment")}}}), &replaced)
	current = getQueued()
	if current.Input != "" || strings.Join(current.AttachmentNames, ",") != "other.txt" {
		t.Fatal(current)
	}
	decodeResult(t, first.call(t, "turn.replaceQueued", map[string]any{"sessionId": id, "executionId": queued.ExecutionID, "input": "Attachment: test", "version": current.Version, "attachments": []attachment{}}), &replaced)
	current = getQueued()
	if current.Input != "Attachment: test" || len(current.AttachmentNames) != 0 {
		t.Fatal(current)
	}
	if reply := first.call(t, "session.compact", map[string]any{"sessionId": id}); reply.Error == nil {
		t.Fatal("compaction admitted with active and queued turns")
	}
	decodeResult(t, second.call(t, "turn.cancelQueued", map[string]any{"sessionId": id, "executionId": queued.ExecutionID}), &source)
	if source["cancelled"] != true {
		t.Fatalf("cancellation returned %v", source)
	}
	if reply := first.call(t, "turn.cancelQueued", map[string]any{"sessionId": id, "executionId": active.ExecutionID}); reply.Error == nil {
		t.Fatal("queue cancellation interrupted active turn")
	}
	var a, b core.TurnSubmission
	for _, out := range []*core.TurnSubmission{&a, &b} {
		key := "waiting-a"
		if out == &b {
			key = "waiting-b"
		}
		decodeResult(t, first.call(t, "turn.submit", map[string]any{"sessionId": id, "submissionId": key, "input": key, "mode": "queue_input"}), out)
	}
	if reply := second.call(t, "turn.cancelWaiting", map[string]any{"sessionId": id}); reply.Error == nil {
		t.Fatal("unscoped cancel accepted")
	}
	var batch struct {
		IDs []string `json:"cancelledExecutionIds"`
	}
	decodeResult(t, second.call(t, "turn.cancelWaiting", map[string]any{"sessionId": id, "executionIds": []string{active.ExecutionID, a.ExecutionID, b.ExecutionID}}), &batch)
	if len(batch.IDs) != 2 || batch.IDs[0] != a.ExecutionID || batch.IDs[1] != b.ExecutionID {
		t.Fatal("cancelled wrong turns", batch.IDs)
	}
	var paused struct {
		Requested bool `json:"requested"`
	}
	decodeResult(t, second.call(t, "turn.pause", map[string]any{"sessionId": id, "executionId": b.ExecutionID}), &paused)
	if paused.Requested {
		t.Fatal("stale pause reached active task")
	}
	provider.release <- struct{}{}
	var finished core.TaskResult
	decodeResult(t, first.call(t, "turn.wait", map[string]any{"sessionId": id, "executionId": active.ExecutionID}), &finished)
	if finished.Status != "completed" {
		t.Fatalf("active turn status = %q", finished.Status)
	}

	var changes struct {
		ExecutionID string
		Status      string
		Files       []json.RawMessage
	}
	decodeResult(t, second.call(t, "turn.changes", map[string]any{"sessionId": id, "executionId": active.ExecutionID}), &changes)
	if changes.ExecutionID != active.ExecutionID || changes.Status != "completed" || len(changes.Files) != 0 {
		t.Fatal("wrong task changes", changes)
	}
	for _, invalid := range []map[string]any{{"sessionId": id, "after": "file"}, {"sessionId": id, "limit": 1000}, {"sessionId": id, "executionId": "not-a-task"}} {
		if reply := second.call(t, "turn.changes", invalid); reply.Error == nil {
			t.Fatal("accepted invalid task query", invalid)
		}
	}
	var completedView viewPage
	decodeResult(t, second.call(t, "session.view", map[string]any{"sessionId": id}), &completedView)
	if completedView.State == nil || completedView.State.Task.Status != core.TaskIdle ||
		completedView.CompletedSourceID != active.ExecutionID || completedView.LastResult == nil || completedView.LastResult.ExecutionID != active.ExecutionID ||
		completedView.LastResult.Status != core.TaskCompleted || len(completedView.LastResult.Response) > 0 {
		t.Fatalf("wrong terminal summary: %+v, state: %+v", completedView.LastResult, completedView.State)
	}

	var pendingActive, pendingQueued core.TurnSubmission
	decodeResult(t, first.call(t, "turn.submit", map[string]any{"sessionId": id, "submissionId": "pending-active", "input": "active to cancel"}), &pendingActive)
	awaitProviderCalls(t, provider.entered, 1)
	decodeResult(t, first.call(t, "turn.submit", map[string]any{"sessionId": id, "submissionId": "pending-queued", "input": "queued to cancel", "mode": "queue_input"}), &pendingQueued)
	var cancelledPending struct {
		CancelledExecutionIDs []string `json:"cancelledExecutionIds"`
	}
	decodeResult(t, first.call(t, "turn.cancelPending", map[string]any{"sessionId": id}), &cancelledPending)
	if len(cancelledPending.CancelledExecutionIDs) != 2 {
		t.Fatalf("turn.cancelPending = %+v", cancelledPending)
	}

	page := first.call(t, "session.historyPage", map[string]any{"sessionId": id})
	if page.Error != nil || (!strings.Contains(string(page.Result), "local attachment notes") || !strings.Contains(string(page.Result), "data:image/png;base64,")) {
		t.Fatalf("history page = %+v", page)
	}
	if reply := first.call(t, "session.rewind", map[string]any{"sessionId": id, "turns": 1, "digest": preview.Digest}); reply.Error == nil {
		t.Fatal("rewind accepted a stale preview")
	}
	decodeResult(t, first.call(t, "session.rewindPreview", map[string]any{"sessionId": id, "turns": 2}), &preview)
	decodeResult(t, first.call(t, "session.rewind", map[string]any{"sessionId": id, "turns": 2, "digest": preview.Digest}), &source)
	if source["removed"] != float64(2) {
		t.Fatalf("rewind = %v", source)
	}
	var forkHistory json.RawMessage
	decodeResult(t, second.call(t, "session.history", map[string]any{"sessionId": fork.ID}), &forkHistory)
	if !strings.Contains(string(forkHistory), "searchable conversation") || strings.Contains(string(forkHistory), "local attachment notes") {
		t.Fatalf("fork history = %s", forkHistory)
	}
}

type scriptedRPCProvider struct {
	mu        sync.Mutex
	responses []*model.ModelResponse
	requests  []model.ModelRequest
}

func (*scriptedRPCProvider) Name() string { return "fixture" }

func (p *scriptedRPCProvider) CreateResponse(_ context.Context, req model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	if len(p.responses) == 0 {
		return rpcTextResponse(), nil
	}
	next := p.responses[0]
	p.responses = p.responses[1:]
	return next, nil
}

func (p *scriptedRPCProvider) StreamResponse(ctx context.Context, req model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	resp, err := p.CreateResponse(ctx, req, profile)
	if err == nil && emit != nil {
		err = emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: resp})
	}
	return resp, err
}

type backgroundCommandExecutor struct {
	started chan struct{}
}

func (e *backgroundCommandExecutor) Execute(ctx context.Context, req tool.CommandRequest) (tool.CommandResult, error) {
	if req.OnOutput != nil {
		_ = req.OnOutput([]byte("daemon-ready\n" + strings.Repeat("x", 70<<10) + "tail-marker"))
	}
	select {
	case e.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	code := 0
	return tool.CommandResult{Output: "daemon-ready\n", ExitCode: &code}, ctx.Err()
}

func TestExtendedRuntimeProtocolCapabilities(t *testing.T) {
	var mcpRequestMu sync.Mutex
	mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpcReq struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpcReq); err != nil {
			t.Errorf("decode MCP request: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeResult := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpcReq.ID,
				"result":  result,
			})
		}
		switch rpcReq.Method {
		case "initialize":
			writeResult(map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeResult(map[string]any{"tools": []any{}})
		case "prompts/list":
			writeResult(map[string]any{"prompts": []any{
				map[string]any{"name": "review", "title": "Code Review", "description": "Review code", "arguments": []any{
					map[string]any{"name": "focus", "required": true},
				}},
			}})
		case "prompts/get":
			mcpRequestMu.Lock()
			_, hasResponses := rpcReq.Params["inputResponses"]
			mcpRequestMu.Unlock()
			if !hasResponses {
				writeResult(map[string]any{
					"resultType": "input_required",
					"inputRequests": map[string]any{
						"ask": map[string]any{
							"method": "elicitation/create",
							"params": map[string]any{"mode": "form"},
						},
					},
				})
				return
			}
			writeResult(map[string]any{
				"description": "Reviewed prompt",
				"messages": []any{
					map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "Prompt body"}},
				},
			})
		case "resources/list":
			writeResult(map[string]any{"resources": []any{
				map[string]any{"uri": "urn:doc:1", "name": "doc1", "mimeType": "text/plain", "size": 12},
			}})
		case "resources/templates/list":
			writeResult(map[string]any{"resourceTemplates": []any{
				map[string]any{"uriTemplate": "urn:doc:{id}", "name": "doc-template", "mimeType": "text/plain"},
			}})
		case "resources/read":
			writeResult(map[string]any{"contents": []any{
				map[string]any{"uri": "urn:doc:1", "mimeType": "text/plain", "text": "Resource content"},
			}})
		default:
			t.Errorf("unexpected MCP method %q", rpcReq.Method)
		}
	}))
	t.Cleanup(mcpServer.Close)

	cmdExec := &backgroundCommandExecutor{started: make(chan struct{}, 1)}
	provider := &scriptedRPCProvider{
		responses: []*model.ModelResponse{
			// 1. Plan turn response
			{Status: "completed", Output: []model.ResponseOutputItem{
				model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{
					model.OutputText{Text: "<proposed_plan>\n1. Inspect files\n2. Run tests\n</proposed_plan>"},
				}},
			}},
			// 2. Plan implementation turn response
			rpcTextResponse(),
			// 3. Question turn response (for question.saveDraft)
			{Status: "completed", Output: []model.ResponseOutputItem{
				model.OutputFunctionCall{CallID: "draft-call", Name: "ask_user", Arguments: `{"questions":[{"id":"q1","question":"Pick DB?","options":[{"label":"SQLite"},{"label":"Postgres"}]}]}`},
			}},
			// 4. Resume after question resolved
			rpcTextResponse(),
			// 5. Background command turn response
			{Status: "completed", Output: []model.ResponseOutputItem{
				model.OutputFunctionCall{CallID: "bg-cmd", Name: "command", Arguments: `{"command":"echo daemon","background":true,"yield_time_ms":50}`},
			}},
			rpcTextResponse(),
		},
	}

	projectCfg := core.DefaultProjectConfig()
	projectCfg.Models = model.Config{
		Providers:      map[string]model.ProviderConfig{"fixture": {Protocol: "responses"}},
		Profiles:       map[string]model.ModelProfile{"fixture": {Provider: "fixture", Model: "fixture-model"}},
		DefaultProfile: "fixture",
	}
	rawMCP, err := mcp.EncodeServers(map[string]mcp.ServerConfig{
		"docs": {Transport: mcp.TransportStreamableHTTP, URL: mcpServer.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	projectCfg.Extensions = map[string]json.RawMessage{
		mcp.ConfigKey: rawMCP,
	}

	runtimeCore, err := bootstrap.New(bootstrap.Config{
		Config: core.Config{
			Workspace:       t.TempDir(),
			StateDir:        t.TempDir(),
			ProjectConfig:   &projectCfg,
			ModelProviders:  map[string]model.Provider{"fixture": provider},
			CommandExecutor: cmdExec,
		},
		Memory: mcp.MemoryConfig{Disabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtimeCore.SetPermissionMode(core.PermissionFullAccess); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtimeCore.Close(context.Background()) })

	service, err := NewWithOptions(runtimeCore.Core, "ext-token", ServerOptions{MCP: runtimeCore, Commands: runtimeCore})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(service)
	t.Cleanup(server.Close)
	client := dialTestRPC(t, server.URL, "ext-token", server.Certificate())
	t.Cleanup(client.close)

	var session sessionSummary
	decodeResult(t, client.call(t, "session.create", map[string]any{}), &session)

	// 1. Test Plan turn + turn.implementPlan (new_context)
	var planSub core.TurnSubmission
	decodeResult(t, client.call(t, "turn.submit", map[string]any{
		"sessionId": session.ID, "submissionId": "plan-1", "input": "Create a plan", "planMode": true,
	}), &planSub)
	var planRes struct {
		core.TaskResult
		ProposedPlan *plan.ProposedPlan `json:"proposedPlan"`
	}
	decodeResult(t, client.call(t, "turn.wait", map[string]any{
		"sessionId": session.ID, "executionId": planSub.ExecutionID,
	}), &planRes)
	if planRes.ProposedPlan == nil || !strings.Contains(planRes.ProposedPlan.Text, "Inspect files") {
		t.Fatalf("proposed plan = %#v", planRes.ProposedPlan)
	}
	var impl plan.Implementation
	decodeResult(t, client.call(t, "turn.implementPlan", map[string]any{
		"submissionId": "apply-plan-1", "sessionId": session.ID, "sourceExecutionId": planSub.ExecutionID, "mode": "new_context",
	}), &impl)
	if impl.SessionID == "" || impl.SessionID == session.ID {
		t.Fatalf("implementPlan session = %q, source = %q", impl.SessionID, session.ID)
	}
	var implRes core.TaskResult
	decodeResult(t, client.call(t, "turn.wait", map[string]any{
		"sessionId": impl.SessionID, "executionId": impl.Submission.ExecutionID,
	}), &implRes)
	if implRes.Status != core.TaskCompleted {
		t.Fatalf("implemented plan status = %q", implRes.Status)
	}

	// 2. Test question.saveDraft + runtime.pending draft round-trip
	var qSub core.TurnSubmission
	decodeResult(t, client.call(t, "turn.submit", map[string]any{
		"sessionId": session.ID, "submissionId": "q-turn", "input": "Ask me a question",
	}), &qSub)
	var qWait askuser.Answer
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var pending []struct {
			Kind         string           `json:"kind"`
			UserQuestion *askuser.Request `json:"userQuestion"`
		}
		decodeResult(t, client.call(t, "runtime.pending", map[string]any{"sessionId": session.ID}), &pending)
		if len(pending) == 1 && pending[0].UserQuestion != nil {
			uq := pending[0].UserQuestion
			qWait = askuser.Answer{
				ExecutionID: uq.ExecutionID, RunID: uq.RunID, InvocationID: uq.InvocationID, CallID: uq.CallID,
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if qWait.CallID == "" {
		t.Fatal("user question did not become pending")
	}
	var draftSaved map[string]bool
	decodeResult(t, client.call(t, "question.saveDraft", map[string]any{
		"sessionId": session.ID,
		"wait":      qWait,
		"draft": askuser.Draft{
			CurrentQuestionID: "q1",
			Responses: []askuser.DraftResponse{
				{QuestionID: "q1", SelectedOption: 1, Notes: "prefer sqlite"},
			},
		},
	}), &draftSaved)
	if !draftSaved["saved"] {
		t.Fatal("question.saveDraft did not report saved=true")
	}
	var pendingWithDraft []struct {
		Kind         string           `json:"kind"`
		UserQuestion *askuser.Request `json:"userQuestion"`
	}
	decodeResult(t, client.call(t, "runtime.pending", map[string]any{"sessionId": session.ID}), &pendingWithDraft)
	if len(pendingWithDraft) != 1 || pendingWithDraft[0].UserQuestion == nil || pendingWithDraft[0].UserQuestion.Draft == nil ||
		pendingWithDraft[0].UserQuestion.Draft.CurrentQuestionID != "q1" {
		t.Fatalf("pending question draft = %#v", pendingWithDraft)
	}
	var questionView struct {
		Pending []struct {
			UserQuestion *askuser.Request `json:"userQuestion"`
		} `json:"pending"`
	}
	decodeResult(t, client.call(t, "session.view", map[string]any{"sessionId": session.ID}), &questionView)
	if len(questionView.Pending) != 1 || questionView.Pending[0].UserQuestion == nil {
		t.Fatal("session view lost pending question")
	}
	if q := questionView.Pending[0].UserQuestion; q.InvocationID != qWait.InvocationID || q.Draft == nil || q.Draft.CurrentQuestionID != "q1" {
		t.Fatal("session view returned the wrong question draft")
	}
	qWait.Answers = []askuser.QuestionResponse{{QuestionID: "q1", Answer: "SQLite"}}
	decodeResult(t, client.call(t, "question.resolve", map[string]any{
		"sessionId": session.ID, "answer": qWait,
	}), &map[string]bool{})
	decodeResult(t, client.call(t, "turn.wait", map[string]any{
		"sessionId": session.ID, "executionId": qSub.ExecutionID,
	}), &planRes)

	// 3. Test background command control (command.list, command.read, command.stop)
	var cmdSub core.TurnSubmission
	decodeResult(t, client.call(t, "turn.submit", map[string]any{
		"sessionId": session.ID, "submissionId": "cmd-turn", "input": "Run background daemon",
	}), &cmdSub)
	select {
	case <-cmdExec.started:
	case <-time.After(5 * time.Second):
		t.Fatal("background command did not start")
	}
	decodeResult(t, client.call(t, "turn.wait", map[string]any{
		"sessionId": session.ID, "executionId": cmdSub.ExecutionID,
	}), &planRes)
	var commands []core.CommandInfo
	decodeResult(t, client.call(t, "command.list", map[string]any{"sessionId": session.ID}), &commands)
	if len(commands) != 1 || !commands[0].Background {
		t.Fatalf("command.list = %#v", commands)
	}
	var cmdOut core.CommandOutput
	decodeResult(t, client.call(t, "command.read", map[string]any{
		"sessionId": session.ID, "commandId": commands[0].ID, "cursor": 0, "waitMs": 100,
	}), &cmdOut)
	if !strings.Contains(cmdOut.Output, "daemon-ready") {
		t.Fatalf("command.read output = %q", cmdOut.Output)
	}
	if cmdOut.Cursor != 0 || cmdOut.NextCursor >= cmdOut.EndCursor || strings.Contains(cmdOut.Output, "tail-marker") {
		t.Fatal("command.read did not return a single contiguous page")
	}
	decodeResult(t, client.call(t, "command.read", map[string]any{
		"sessionId": session.ID, "commandId": commands[0].ID, "tail": true,
	}), &cmdOut)
	if !strings.HasSuffix(cmdOut.Output, "tail-marker") || cmdOut.Cursor == 0 || cmdOut.NextCursor != cmdOut.EndCursor {
		t.Fatal("tail did not reach live end")
	}
	if reply := client.call(t, "command.read", map[string]any{
		"sessionId": session.ID, "commandId": commands[0].ID, "tail": true, "cursor": 1,
	}); reply.Error == nil {
		t.Fatal("accepted conflicting log positions")
	}
	var target struct {
		ID        string `json:"id"`
		TailLines int    `json:"tailLines"`
	}
	decodeResult(t, client.call(t, "command.resolve", map[string]any{"sessionId": session.ID, "target": commands[0].ID[:8] + " --tail 1"}), &target)
	if target.ID != commands[0].ID || target.TailLines != 1 {
		t.Fatal("wrong resolved target", target)
	}
	decodeResult(t, client.call(t, "command.read", map[string]any{"sessionId": session.ID, "commandId": target.ID, "tail": true, "tailLines": 1}), &cmdOut)
	if len(cmdOut.Output) <= 64<<10 || strings.Contains(cmdOut.Output, "daemon-ready") {
		t.Fatal("line tail lost retained bytes")
	}
	if reply := client.call(t, "command.stopMatching", map[string]any{"sessionId": session.ID, "target": "all extra"}); reply.Error == nil {
		t.Fatal("invalid stop accepted")
	}
	var stopped struct {
		Stopped []string `json:"stopped"`
	}
	decodeResult(t, client.call(t, "command.stopMatching", map[string]any{"sessionId": session.ID, "target": target.ID[:8]}), &stopped)
	if len(stopped.Stopped) != 1 || stopped.Stopped[0] != target.ID {
		t.Fatal("stop by prefix failed")
	}
	decodeResult(t, client.call(t, "command.stop", map[string]any{
		"sessionId": session.ID, "commandId": commands[0].ID,
	}), &cmdOut)
	if cmdOut.Command.Status.Active() {
		t.Fatalf("command status after stop = %q", cmdOut.Command.Status)
	}

	// 4. Test Goal lifecycle (goal.create, goal.get, goal.pause, goal.edit, goal.setBudget, goal.clear)
	var goalSession sessionSummary
	decodeResult(t, client.call(t, "session.create", map[string]any{}), &goalSession)
	budget := int64(50000)
	var createdGoal goals.Goal
	decodeResult(t, client.call(t, "goal.create", map[string]any{
		"sessionId": goalSession.ID, "objective": "Initial goal", "tokenBudget": budget,
	}), &createdGoal)
	if createdGoal.Objective != "Initial goal" || createdGoal.TokenBudget == nil || *createdGoal.TokenBudget != budget {
		t.Fatalf("goal.create = %#v", createdGoal)
	}
	var pausedGoal goals.Goal
	decodeResult(t, client.call(t, "goal.pause", map[string]any{"sessionId": goalSession.ID}), &pausedGoal)
	if pausedGoal.Status != goals.StatusPaused {
		t.Fatalf("goal.pause status = %q", pausedGoal.Status)
	}
	var editedGoal goals.Goal
	decodeResult(t, client.call(t, "goal.edit", map[string]any{
		"sessionId": goalSession.ID, "objective": "Updated goal objective",
	}), &editedGoal)
	if editedGoal.Objective != "Updated goal objective" {
		t.Fatalf("goal.edit = %#v", editedGoal)
	}
	newBudget := int64(80000)
	decodeResult(t, client.call(t, "goal.setBudget", map[string]any{
		"sessionId": goalSession.ID, "tokenBudget": newBudget,
	}), &editedGoal)
	if editedGoal.TokenBudget == nil || *editedGoal.TokenBudget != newBudget {
		t.Fatalf("goal.setBudget = %#v", editedGoal.TokenBudget)
	}
	var gotGoal struct {
		Goal *goals.Goal `json:"goal"`
	}
	decodeResult(t, client.call(t, "goal.get", map[string]any{"sessionId": goalSession.ID}), &gotGoal)
	if gotGoal.Goal == nil || gotGoal.Goal.Objective != "Updated goal objective" {
		t.Fatalf("goal.get = %#v", gotGoal)
	}
	var goalView viewPage
	decodeResult(t, client.call(t, "session.view", map[string]any{"sessionId": goalSession.ID}), &goalView)
	if goalView.Goal == nil || goalView.Goal.ID != gotGoal.Goal.ID || goalView.Goal.Revision != gotGoal.Goal.Revision || goalView.Goal.Status != goals.StatusPaused {
		t.Fatalf("session goal did not match goal.get: %+v", goalView.Goal)
	}
	var cleared map[string]bool
	decodeResult(t, client.call(t, "goal.clear", map[string]any{"sessionId": goalSession.ID}), &cleared)
	if !cleared["cleared"] {
		t.Fatal("goal.clear did not return cleared=true")
	}

	// 5. Test MCP inspection, prompts/resources, and subscription-gated user interaction
	var servers []mcp.ServerStatus
	decodeResult(t, client.call(t, "mcp.servers", map[string]any{}), &servers)
	if len(servers) != 1 || servers[0].Name != "docs" || servers[0].Enabled {
		t.Fatalf("mcp.servers = %#v", servers)
	}
	var enabledMap map[string]bool
	decodeResult(t, client.call(t, "mcp.enable", map[string]any{"serverName": "docs"}), &enabledMap)
	if !enabledMap["enabled"] {
		t.Fatal("mcp.enable did not enable docs server")
	}
	var prompts []mcp.Prompt
	decodeResult(t, client.call(t, "mcp.listPrompts", map[string]any{"sessionId": session.ID, "serverName": "docs"}), &prompts)
	if len(prompts) != 1 || prompts[0].Name != "review" {
		t.Fatalf("mcp.listPrompts = %#v", prompts)
	}
	var resources []mcp.Resource
	decodeResult(t, client.call(t, "mcp.listResources", map[string]any{"sessionId": session.ID, "serverName": "docs"}), &resources)
	if len(resources) != 1 || resources[0].URI != "urn:doc:1" {
		t.Fatalf("mcp.listResources = %#v", resources)
	}
	var templates []mcp.ResourceTemplate
	decodeResult(t, client.call(t, "mcp.listResourceTemplates", map[string]any{"sessionId": session.ID, "serverName": "docs"}), &templates)
	if len(templates) != 1 || templates[0].URITemplate != "urn:doc:{id}" {
		t.Fatalf("mcp.listResourceTemplates = %#v", templates)
	}
	var resourceInput json.RawMessage
	decodeResult(t, client.call(t, "mcp.readResource", map[string]any{
		"sessionId": session.ID, "serverName": "docs", "uri": "urn:doc:1",
	}), &resourceInput)
	if !strings.Contains(string(resourceInput), "Resource content") {
		t.Fatalf("mcp.readResource = %s", resourceInput)
	}

	// Without an active subscription, MCP elicitation during mcp.getPrompt must fail with user_interaction_unsupported.
	unsubscribedPrompt := client.call(t, "mcp.getPrompt", map[string]any{
		"sessionId": session.ID, "serverName": "docs", "promptName": "review",
	})
	if unsubscribedPrompt.Error == nil || !strings.Contains(string(unsubscribedPrompt.Error.Data), "user_interaction_unsupported") {
		t.Fatalf("unsubscribed mcp.getPrompt error = %#v", unsubscribedPrompt.Error)
	}

	// Subscribe to the session so SetUserInteractionAvailable(true) is activated automatically.
	decodeResult(t, client.call(t, "runtime.subscribe", map[string]any{
		"sessionId": session.ID, "subscriptionId": "mcp-sub", "afterCursor": 0,
	}), &map[string]string{})

	secondClient := dialTestRPC(t, server.URL, "ext-token", server.Certificate())
	t.Cleanup(secondClient.close)
	promptReplyCh := make(chan testRPCReply, 1)
	go func() {
		promptReplyCh <- client.call(t, "mcp.getPrompt", map[string]any{
			"sessionId": session.ID, "serverName": "docs", "promptName": "review",
		})
	}()

	var interactionID string
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var pending []mcp.InteractionRequest
		decodeResult(t, secondClient.call(t, "mcp.pendingInteractions", map[string]any{"sessionId": session.ID}), &pending)
		if len(pending) > 0 {
			interactionID = pending[0].ID
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if interactionID == "" {
		t.Fatal("MCP user interaction did not appear in mcp.pendingInteractions")
	}
	decodeResult(t, secondClient.call(t, "interaction.resolve", map[string]any{
		"sessionId": session.ID,
		"id":        interactionID,
		"response":  map[string]any{"action": "accept", "content": map[string]any{"focus": "security"}},
	}), &map[string]bool{})

	promptReply := <-promptReplyCh
	var promptResult mcp.PromptResult
	decodeResult(t, promptReply, &promptResult)
	if promptResult.Description != "Reviewed prompt" {
		t.Fatalf("mcp.getPrompt result = %#v", promptResult)
	}

	// Unsubscribing disables MCP user interaction for the session again.
	decodeResult(t, client.call(t, "runtime.unsubscribe", map[string]any{"subscriptionId": "mcp-sub"}), &map[string]bool{})
	afterUnsubPrompt := client.call(t, "mcp.getPrompt", map[string]any{
		"sessionId": session.ID, "serverName": "docs", "promptName": "review",
	})
	if afterUnsubPrompt.Error == nil || !strings.Contains(string(afterUnsubPrompt.Error.Data), "user_interaction_unsupported") {
		t.Fatalf("mcp.getPrompt after unsubscribe error = %#v", afterUnsubPrompt.Error)
	}
	decodeResult(t, client.call(t, "mcp.disable", map[string]any{"serverName": "docs"}), &enabledMap)
	if enabledMap["enabled"] {
		t.Fatal("mcp.disable did not report enabled=false")
	}
}

func TestRecoverExecutionPresence(t *testing.T) {
	provider := &scriptedRPCProvider{responses: []*model.ModelResponse{
		{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "select1", Name: "select_tool_category", Arguments: `{"category":"files"}`}}},
		{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "select2", Name: "select_tool_category", Arguments: `{"category":"files"}`}}},
		rpcTextResponse(),
	}}
	runtimeCore, err := bootstrap.New(bootstrap.Config{Config: core.Config{
		Workspace: t.TempDir(), StateDir: t.TempDir(),
		ModelConfig: &model.Config{
			Providers:      map[string]model.ProviderConfig{"fixture": {Protocol: "responses"}},
			Profiles:       map[string]model.ModelProfile{"fixture": {Provider: "fixture", Model: "fixture-model"}},
			DefaultProfile: "fixture",
		},
		ModelProviders: map[string]model.Provider{"fixture": provider},
	}, Memory: mcp.MemoryConfig{Disabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer runtimeCore.Close(context.Background())
	token := rand.Text()
	service, err := New(runtimeCore.Core, token)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(service)
	defer server.Close()
	client := dialTestRPC(t, server.URL, token, server.Certificate())
	defer client.close()
	var session sessionSummary
	decodeResult(t, client.call(t, "session.create", map[string]any{}), &session)
	var sub core.TurnSubmission
	decodeResult(t, client.call(t, "turn.submit", map[string]any{"sessionId": session.ID, "submissionId": "limited", "input": "inspect files", "execution": core.ExecutionOptions{MaxSteps: 1}}), &sub)
	wait := func(want core.TaskStatus) {
		t.Helper()
		var result core.TurnResult
		decodeResult(t, client.call(t, "turn.wait", map[string]any{"sessionId": session.ID, "executionId": sub.ExecutionID}), &result)
		if result.Status != want {
			t.Fatalf("got %s want %s", result.Status, want)
		}
	}
	wait(core.TaskPaused)
	decodeResult(t, client.call(t, "turn.recover", map[string]any{"sessionId": session.ID}), &sub)
	wait(core.TaskPaused)
	decodeResult(t, client.call(t, "turn.recover", map[string]any{"sessionId": session.ID, "execution": core.ExecutionOptions{}}), &sub)
	wait(core.TaskCompleted)
}

func TestSubscribeSignalsUnexpectedCloseExactlyOnce(t *testing.T) {
	for _, mode := range []string{"failure", "eof", "unsubscribe"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := connection{ctx: t.Context(), sendQueue: make(chan []byte, 3)}
			events := make(chan core.Event, 1)
			if mode == "failure" {
				events <- core.Event{Kind: core.EventRuntimeStreamFailed, SessionID: "s"}
			}
			if mode == "unsubscribe" {
				cancel()
			}
			close(events)
			c.forwardEvents(ctx, "sub", "s", events)
			if mode == "unsubscribe" {
				if len(c.sendQueue) != 0 {
					t.Fatal("cancellation reported as loss")
				}
			} else if len(c.sendQueue) != 1 || !strings.Contains(string(<-c.sendQueue), "runtime_stream_failed") {
				t.Fatal("expected one failure")
			}
		})
	}
}

func checkSubscriptionView(t *testing.T, client, other *testRPCClient, id, otherID string, count int) {
	t.Helper()
	const sub = "timeline"
	call := func(method string, params map[string]any, out any) {
		t.Helper()
		params["sessionId"] = id
		decodeResult(t, client.call(t, method, params), out)
	}
	var result map[string]any
	call("runtime.subscribe", map[string]any{"subscriptionId": sub, "fromNow": true}, &result)
	read := func(base string) viewPage {
		t.Helper()
		var page viewPage
		call("session.view", map[string]any{"subscriptionId": sub, "baseRevision": base}, &page)
		return page
	}
	first := read("")
	if !first.Done || first.NextOffset != count || first.ReplaceFrom != 0 || len(first.Entries) != count {
		t.Fatal("expected the full initial view")
	}
	call("session.setTitle", map[string]any{"title": "new title"}, &result)
	current := read(first.Revision)
	if !current.Done || current.ReplaceFrom != count || current.NextOffset != count || len(current.Entries) != 0 ||
		current.Session == nil || current.Session.Title != "new title" || current.State == nil {
		t.Fatal("metadata-only change must return fresh state without history")
	}
	for _, bad := range []struct {
		client  *testRPCClient
		session string
	}{{client, otherID}, {other, id}} {
		if bad.client.call(t, "session.view", map[string]any{"sessionId": bad.session, "subscriptionId": sub, "baseRevision": first.Revision}).Error == nil {
			t.Fatal("accepted another session or connection's subscription")
		}
	}
	var preview struct{ Digest string }
	call("session.rewindPreview", map[string]any{"turns": 2}, &preview)
	call("session.rewind", map[string]any{"turns": 2, "digest": preview.Digest}, &result)
	truncated := read(first.Revision)
	if !truncated.Done || truncated.ReplaceFrom != count-2 || truncated.NextOffset != count-2 || len(truncated.Entries) != 0 || truncated.Revision == first.Revision {
		t.Fatalf("rewind response start=%d end=%d count=%d", truncated.ReplaceFrom, truncated.NextOffset, len(truncated.Entries))
	}
	if stale := read(first.Revision); stale.ReplaceFrom != 0 || len(stale.Entries) != count-2 {
		t.Fatal("stale baseline did not fall back to a full view")
	}
	decodeResult(t, client.call(t, "runtime.unsubscribe", map[string]any{"subscriptionId": sub}), &result)
	if client.call(t, "session.view", map[string]any{"sessionId": id, "subscriptionId": sub}).Error == nil {
		t.Fatal("accepted a retired subscription")
	}
	call("runtime.subscribe", map[string]any{"subscriptionId": sub, "fromNow": true}, &result)
	if fresh := read(truncated.Revision); fresh.ReplaceFrom != 0 || len(fresh.Entries) != count-2 {
		t.Fatal("reused subscription ID retained the previous baseline")
	}
	decodeResult(t, client.call(t, "runtime.unsubscribe", map[string]any{"subscriptionId": sub}), &result)
}

func TestSessionSummaryProjectsCompactedEstimate(t *testing.T) {
	s := core.Session{ContextEstimate: 26401, AgentContext: json.RawMessage(`{"private":"do not expose"}`)}
	raw, err := json.Marshal(summarizeSession(s))
	if err != nil || !strings.Contains(string(raw), `"contextEstimate":26401`) || strings.Contains(string(raw), "private") {
		t.Fatal("missing estimate or private metadata in RPC summary")
	}
}
