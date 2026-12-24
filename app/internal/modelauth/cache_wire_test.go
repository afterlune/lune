package modelauth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	codingprompt "github.com/afterlune/lune/app/extensions/prompt"
	workflowplan "github.com/afterlune/lune/app/extensions/workflow/plan"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/model"
	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/afterlune/lune/app/internal/host/tool"
	codingtools "github.com/afterlune/lune/app/tools"
)

type cacheFixtureTool struct{ calls *atomic.Int32 }

func (cacheFixtureTool) Definition() tool.Definition {
	return tool.Definition{Name: "cache_fixture", Parameters: json.RawMessage(`{"type":"object","properties":{}}`)}
}

func (t cacheFixtureTool) Run(context.Context, json.RawMessage) tool.Result {
	t.calls.Add(1)
	return tool.Result{Output: strings.Repeat("private fixture result\n", 2500)}
}

func TestChatGPTCacheWireAcrossToolRoundsAndTurns(t *testing.T) {
	type request struct {
		Input        []json.RawMessage
		Tools        json.RawMessage
		ToolChoice   json.RawMessage `json:"tool_choice"`
		Key          string          `json:"prompt_cache_key"`
		Thread       string
		Session      string
		Instructions string
	}
	requests := make(chan request, 9)
	outputs := []string{
		`{"type":"function_call","call_id":"select","name":"select_tool_category","arguments":"{\"category\":\"cache_fixture\"}"}`,
		`{"type":"function_call","call_id":"fixture","name":"cache_fixture","arguments":"{}"}`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done"}]}`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done"}]}`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done"}]}`,
		`{"type":"function_call","call_id":"ro-write","name":"cache_fixture","arguments":"{}"}`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done"}]}`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done"}]}`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done"}]}`,
	}
	var next atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body request
		index := int(next.Add(1)) - 1
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || index >= len(outputs) {
			http.Error(w, "unexpected fixture request", http.StatusBadRequest)
			return
		}
		body.Thread = r.Header.Get("thread-id")
		body.Session = r.Header.Get("session-id")
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("x-codex-turn-state", "private turn state")
		fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[%s],\"usage\":{\"input_tokens\":10000,\"input_tokens_details\":{\"cached_tokens\":2048,\"cache_write_tokens\":512}}}}\n\n", outputs[index])
	}))
	defer server.Close()

	manager := New(nil)
	manager.openai = server.URL
	account := Account{ID: "fixture", Kind: ChatGPT, Connected: true, Selected: "gpt-6-luna", Models: []Model{{ID: "gpt-6-luna"}}}
	manager.memory[account.ID] = credential{Account: account, Token: "private fixture bearer", Expiry: time.Now().Add(time.Hour)}
	project := core.DefaultProjectConfig()
	manager.Apply(&project.Models, []Account{account}, false)
	var logs bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var calls atomic.Int32
	workspace := t.TempDir()
	toolset, err := codingtools.NewToolset(codingtools.ToolsetOptions{Workspace: workspace, BuiltIns: codingtools.BuiltInToolsAll, CommandExecutor: codingtools.DirectCommandExecutor{}})
	if err != nil {
		t.Fatal(err)
	}
	defer toolset.Close(context.Background())
	sessionStore := storageMemory.NewSessionStore()
	config := core.Config{
		Workspace: workspace, ProjectConfig: &project,
		SessionStore:        sessionStore,
		ContextContributors: []ext.ContextContributor{codingprompt.Contributor{Tools: toolset, BuiltinCommand: true}, workflowplan.Contributor{}},
		ProtocolAdapters:    []model.ProtocolAdapter{manager.Adapter()}, Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
		Tools: append(toolset.Registrations(), tool.Registration{Tool: cacheFixtureTool{calls: &calls}, Metadata: tool.Metadata{
			Category: tool.Category{Name: "cache_fixture", Description: "Fixture tools"}, PermissionClass: tool.PermissionWorkspaceWrite,
		}}),
	}
	client, err := core.New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())
	if err := client.SetPermissionMode(core.PermissionWorkspace); err != nil {
		t.Fatal(err)
	}
	session, err := client.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, prompt := range []string{"private fixture prompt", "Continue", "Switch to plan", "Switch to read-only"} {
		if i == 3 {
			if err := client.SetPermissionMode(core.PermissionReadOnly); err != nil {
				t.Fatal(err)
			}
		}
		input, err := core.NewTaskInput(prompt)
		if err != nil {
			t.Fatal(err)
		}
		result, err := client.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input, Extensions: workflowplan.TurnExtensions(i == 2)})
		if err != nil || result.Status != core.TaskCompleted {
			t.Fatalf("fixture task status=%s error=%v", result.Status, err)
		}
	}
	if err := client.Close(ctx); err != nil {
		t.Fatal(err)
	}
	reopened, err := core.New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	if err := reopened.SetPermissionMode(core.PermissionWorkspace); err != nil {
		t.Fatal(err)
	}
	for _, modelID := range []string{"", "gpt-5.5"} {
		input, err := core.NewTaskInput("Continue after restart")
		if err != nil {
			t.Fatal(err)
		}
		result, err := reopened.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input, Model: modelID})
		if err != nil || result.Status != core.TaskCompleted {
			t.Fatalf("reopened task status=%s error=%v", result.Status, err)
		}
	}
	if len(requests) != 9 {
		t.Fatalf("got %d requests, want 9", len(requests))
	}
	first, discovery, result, followup := <-requests, <-requests, <-requests, <-requests
	plan, readOnly, readOnlyRejected := <-requests, <-requests, <-requests
	restored, olderModel := <-requests, <-requests
	if first.Key == "" || first.Thread == "" || first.Session != first.Key {
		t.Fatal("missing cache affinity")
	}
	if first.Instructions != "" || len(first.Input) != 3 ||
		!bytes.Contains(first.Input[0], []byte(`"role":"developer"`)) ||
		!bytes.Contains(first.Input[0], []byte("Follow the latest user direction")) ||
		!bytes.Contains(first.Input[1], []byte(`"role":"developer"`)) ||
		!bytes.Contains(first.Input[1], []byte("Execution permissions: workspace")) ||
		!bytes.Contains(first.Input[1], []byte("Shell: ")) ||
		!bytes.Contains(first.Input[2], []byte(`"role":"user"`)) ||
		!bytes.Contains(first.Input[2], []byte("private fixture prompt")) {
		t.Fatal("expected stable scope and permission context followed by the original user input")
	}
	countMode := func(req request, mode string) int {
		count := 0
		for _, item := range req.Input {
			if bytes.Contains(item, []byte(`"role":"developer"`)) && bytes.Contains(item, []byte(mode)) {
				count++
			}
		}
		return count
	}
	if countMode(followup, "Host platform:") != 1 {
		t.Fatal("environment repeated across tool rounds or follow-up")
	}
	if planCount, readCount, restoredCount := countMode(plan, "Task mode: Plan"), countMode(readOnly, "Task mode: Plan"), countMode(restored, "Task mode: Plan"); planCount != 1 || readCount != 1 || restoredCount != 1 {
		t.Fatalf("Plan prompt copies: active=%d read-only=%d restored=%d, want 1/1/1 in append-only history", planCount, readCount, restoredCount)
	}
	if countMode(readOnly, "Task mode: Normal") != 0 || countMode(restored, "Task mode: Normal") != 0 {
		t.Fatal("Core synthesized a Plan exit prompt instead of letting the extension clear its context")
	}
	checkContext := func(req request, permission string, active bool) {
		t.Helper()
		for i := len(req.Input) - 1; i >= 0; i-- {
			item := req.Input[i]
			if !bytes.Contains(item, []byte(`"role":"developer"`)) || !bytes.Contains(item, []byte("[Runtime context]")) {
				continue
			}
			if !bytes.Contains(item, []byte("Execution permissions: "+permission)) || bytes.Contains(item, []byte("Task mode: Plan")) != active {
				t.Fatalf("unexpected latest runtime context: %s", item)
			}
			return
		}
		t.Fatal("missing runtime context")
	}
	checkContext(plan, "workspace", true)
	checkContext(readOnly, "read-only", false)
	checkContext(readOnlyRejected, "read-only", false)
	checkContext(restored, "workspace", false)
	if restored.Key != first.Key || restored.Thread != first.Thread || restored.Instructions != "" ||
		len(restored.Input) < len(first.Input) || !reflect.DeepEqual(restored.Input[:len(first.Input)], first.Input) {
		t.Fatal("reopening the session changed the fixed prefix or affinity")
	}
	for _, item := range restored.Input[len(first.Input):] {
		if bytes.Equal(item, first.Input[0]) || bytes.Equal(item, first.Input[2]) {
			t.Fatal("reopening duplicated the first user input")
		}
	}
	if !strings.Contains(olderModel.Instructions, "Follow the latest user direction") || len(olderModel.ToolChoice) != 0 {
		t.Fatal("model override inherited the selected profile's append-only tool mode")
	}
	previous := first
	for i, current := range []request{discovery, result, followup} {
		if !bytes.Equal(current.Tools, first.Tools) || current.Key != first.Key ||
			current.Thread != first.Thread || current.Session != first.Session || current.Instructions != "" {
			t.Fatalf("request %d changed the top-level tools or affinity", i+2)
		}
		if len(current.Input) <= len(previous.Input) || !reflect.DeepEqual(current.Input[:len(previous.Input)], previous.Input) {
			t.Fatalf("request %d did not preserve the wire input prefix", i+2)
		}
		previous = current
	}
	if string(first.ToolChoice) != `"auto"` || !bytes.Equal(discovery.ToolChoice, first.ToolChoice) ||
		!bytes.Equal(result.ToolChoice, first.ToolChoice) || !bytes.Equal(followup.ToolChoice, first.ToolChoice) {
		t.Fatal("tool discovery changed the top-level tool choice")
	}
	if !bytes.Equal(followup.Tools, plan.Tools) || !bytes.Equal(followup.ToolChoice, plan.ToolChoice) {
		t.Fatal("plan mode altered the top-level tools or tool choice")
	}
	if bytes.Equal(plan.Tools, readOnly.Tools) {
		t.Fatal("read-only mode did not narrow the top-level tools")
	}
	if !bytes.Contains(readOnly.ToolChoice, []byte(`"allowed_tools"`)) ||
		bytes.Contains(readOnly.ToolChoice, []byte(`"cache_fixture"`)) ||
		!bytes.Equal(readOnly.ToolChoice, readOnlyRejected.ToolChoice) || calls.Load() != 1 {
		t.Fatal("read-only mode did not block the previously discovered tool")
	}
	if !bytes.Contains(result.Input[len(result.Input)-1], []byte("private fixture result")) {
		t.Fatal("large tool output was not sent")
	}
	type traceEntry struct {
		Message  string   `json:"msg"`
		ID       string   `json:"request_id"`
		Compared bool     `json:"compared"`
		Changed  []string `json:"changed"`
		Common   int      `json:"common_input_items"`
		Read     int      `json:"cached_tokens"`
		Write    int      `json:"cache_write_tokens"`
	}
	var wire, usage []traceEntry
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var entry traceEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatal(err)
		}
		switch entry.Message {
		case "model cache wire request":
			wire = append(wire, entry)
		case "model cache wire usage":
			usage = append(usage, entry)
		}
	}
	if len(wire) != 9 || len(usage) != 9 || wire[0].Compared || wire[7].Compared ||
		!wire[3].Compared || wire[3].Common != len(result.Input) ||
		!reflect.DeepEqual(wire[1].Changed, []string{"x-codex-turn-state"}) {
		t.Fatalf("unexpected wire diagnostics: %+v, usage: %+v", wire, usage)
	}
	if !wire[4].Compared || slices.Contains(wire[4].Changed, "tools") || slices.Contains(wire[4].Changed, "tool_choice") {
		t.Fatalf("plan mode unexpectedly altered tools or tool_choice: %+v", wire[4])
	}
	if !wire[5].Compared || !slices.Contains(wire[5].Changed, "tool_choice") {
		t.Fatalf("read-only mode did not record the allowlist change: %+v", wire[5])
	}
	for i := range wire {
		if wire[i].ID == "" || wire[i].ID != usage[i].ID || usage[i].Read != 2048 || usage[i].Write != 512 {
			t.Fatalf("unexpected usage for request %d: %+v", i+1, usage[i])
		}
	}
	for _, secret := range []string{first.Key, first.Thread, "private fixture prompt", "private fixture result", "private turn state", "private fixture bearer"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatal("diagnostics contain private request data")
		}
	}
}
