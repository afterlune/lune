package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type checkpointRequester struct {
	scriptedRequester
	inputs []model.ModelRequest
	result *model.ModelResponse
	err    error
}

func (r *checkpointRequester) CompactResponse(ctx context.Context, req model.ModelRequest) (*model.ModelResponse, error) {
	if modelruntime.UsagePurposeFromContext(ctx) != modelruntime.UsagePurposeCompaction || req.PromptCache == nil || req.PromptCache.ThreadID == "" {
		return nil, errors.New("missing identity or accounting")
	}
	r.inputs = append(r.inputs, req)
	return r.result, r.err
}

func TestTriggerCheckpointPreservesTailAndTools(t *testing.T) {
	read := &namedRecordingTool{name: "read_file"}
	registry, err := tool.NewRegistry(toolRegistration(read, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceRead, true))
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	registry.SetPermissionMode(tool.PermissionModeFullAccess)
	req := &checkpointRequester{result: mustDecodeResponse(t, `{"status":"completed","output":[{"type":"compaction","encrypted_content":"checkpoint-one"}]}`)}
	var reported int64
	agent, err := NewWithOptions(req, registry, AgentOptions{ID: "lead", Model: "m", CompactionObserver: func(e ContextCompactionEvent) {
		if e.Stage == "completed" {
			reported = e.AfterTokens
		}
	}, Compaction: model.CompactionSupport{Explicit: true}, CurrentPermissionMode: func() string { return string(tool.PermissionModeFullAccess) }})
	if err != nil {
		t.Fatal(err)
	}
	msg := func(role model.Role, text string) model.InputMessage {
		return model.InputMessage{Role: role, Content: model.NewMessageText(text)}
	}
	state := State{RunID: "session", AgentID: "lead", Compaction: model.CompactionSupport{Explicit: true}, AppendOnlyTools: true, SelectedCategories: []string{"files"}, PermissionOverride: string(tool.PermissionModeFullAccess)}
	state.ContextWindow = 40000
	state.AutoCompact = true
	state.AutoCompactThreshold = 0.12
	state.History = *model.NewResponseInputItems(msg(model.RoleUser, "preserve"), msg(model.RoleAssistant, strings.Repeat("old context ", 3000)), msg(model.RoleUser, "active input"))
	state.Transcript = state.History
	original := string(mustMarshal(t, state.Transcript))
	for round := range 2 {
		if round > 0 {
			req.result = mustDecodeResponse(t, `{"status":"completed","output":[{"type":"compaction","encrypted_content":"checkpoint-two"}]}`)
			state.History.Items = append(state.History.Items, msg(model.RoleAssistant, strings.Repeat("next turn ", 3200)), msg(model.RoleUser, "next active input"))
		}
		next, request, changed, err := agent.prepareCompaction(t.Context(), state, model.ModelRequest{Model: "m", Input: &state.History}, "threshold", false)
		if err != nil || !changed || len(req.inputs) != round+1 {
			t.Fatalf("round %d: %v", round, err)
		}
		if reported != modelruntime.EstimateInputTokens(request) || request.ToolChoice == nil {
			t.Fatal("completion excluded restored declarations or tool choice")
		}
		head := string(mustMarshal(t, req.inputs[round].Input))
		if round == 0 && strings.Contains(head, "active input") || round == 1 && (!strings.Contains(head, "checkpoint-one") || strings.Contains(head, "next active input")) {
			t.Fatal("wrong checkpoint prefix")
		}
		if string(mustMarshal(t, next.Transcript)) != original {
			t.Fatal("display history changed")
		}
		agent.ensureToolAdditions(t.Context(), &next, agent.permissionMode(next))
		if len(request.Input.Items) != 3 || len(next.History.Items) != 3 {
			t.Fatal("missing or duplicate declaration")
		}
		if _, ok := request.Input.Items[1].(model.InputAdditionalTools); !ok {
			t.Fatal("tool missing before retained user message")
		}
		if !strings.Contains(string(mustMarshal(t, request.Input.Items[2])), "active input") {
			t.Fatal("active user text lost")
		}
		state = next
	}
}

func TestTriggerRejectsInvalidCheckpoint(t *testing.T) {
	request := model.ModelRequest{Model: "m", Input: model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("test")})}
	for _, raw := range []string{`{}`, `{"status":"incomplete","output":[{"type":"compaction","encrypted_content":"x"}]}`, `{"output":[{"type":"compaction","encrypted_content":""}]}`, `{"model":"other","output":[{"type":"compaction","encrypted_content":"x"}]}`, `{"output":[{"type":"compaction","encrypted_content":"x"},{"type":"function_call","call_id":"c"}]}`} {
		r := &checkpointRequester{result: mustDecodeResponse(t, raw)}
		a := Agent{requester: r, options: AgentOptions{ID: "lead"}}
		if result, err := a.compactWindow(t.Context(), "session", request, contextengine.Decision{Head: request.Input.Items}, 1000); err == nil || result.Compacted {
			t.Fatal("accepted invalid checkpoint")
		}
	}
	r := &checkpointRequester{}
	a := Agent{requester: r}
	request.Input = model.NewResponseInputItems(model.UnknownInputItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"pending"}`)})
	if _, err := a.compactWindow(t.Context(), "session", request, contextengine.Decision{Head: request.Input.Items}, 1000); err == nil || len(r.inputs) > 0 {
		t.Fatal("sent an unresolved tool exchange")
	}
}

func TestRestoredCheckpointBudget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		size   int
		reject bool
	}{
		{"fits", 128, false}, {"restored-overflow", 10000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &checkpointRequester{result: &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{model.OutputCompaction{EncryptedContent: strings.Repeat("c", tc.size)}}}}
			var events []ContextCompactionEvent
			a, err := NewWithOptions(req, streamRegistry(t), AgentOptions{ID: "lead", Model: "m", Compaction: model.CompactionSupport{Explicit: true}, CompactionObserver: func(e ContextCompactionEvent) { events = append(events, e) }})
			if err != nil {
				t.Fatal(err)
			}
			s := State{RunID: "session", AgentID: "lead", Compaction: a.options.Compaction}
			s.ContextWindow = 8000
			s.ReserveOutputTokens = 1000
			s.AutoCompact = true
			s.AutoCompactThreshold = .7
			msg := func(role model.Role, text string) model.InputMessage {
				return model.InputMessage{Role: role, Content: model.NewMessageText(text)}
			}
			s.History = *model.NewResponseInputItems(msg(model.RoleUser, "early"), msg(model.RoleDeveloper, guidancePrefix+strings.Repeat("guide ", 4000)), msg(model.RoleAssistant, strings.Repeat("done ", 320)), msg(model.RoleUser, "latest"))
			request := model.ModelRequest{Model: "m", Input: &s.History}
			original := string(mustMarshal(t, s.History))
			next, updated, ok, err := a.prepareCompaction(t.Context(), s, request, "threshold", false)
			if len(events) != 2 || events[0].Stage != "started" {
				t.Fatalf("events: %+v", events)
			}
			if tc.reject {
				if err == nil || ok || events[1].Stage != "failed" || events[1].AfterTokens <= 7000 || updated.Input != request.Input || string(mustMarshal(t, next.History)) != original || next.LastRequest.Compacted {
					t.Fatalf("failed candidate leaked: %+v %v", events, err)
				}
			} else if err != nil || !ok || events[1].Stage != "completed" || events[1].AfterTokens != modelruntime.EstimateInputTokens(updated) || countHostMessages(next.History) != 1 {
				t.Fatalf("final estimate: %+v %v", events, err)
			}
			manual, err := a.CompactManual(t.Context(), "session", TaskOptions{ContextWindow: 8000, ReserveOutputTokens: 1000}, request)
			if (err != nil) != tc.reject || manual.Compacted == tc.reject || string(mustMarshal(t, s.History)) != original {
				t.Fatalf("manual accepted=%v err=%v", manual.Compacted, err)
			}
		})
	}
}

type timeoutCheckpoint struct {
	scriptedRequester
	calls int
}

func (p *timeoutCheckpoint) CompactResponse(ctx context.Context, _ model.ModelRequest) (*model.ModelResponse, error) {
	p.calls++
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("missing deadline")
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestManualCheckpointHonorsModelTimeout(t *testing.T) {
	p := &timeoutCheckpoint{}
	a, err := NewWithOptions(p, streamRegistry(t), AgentOptions{Model: "m", Compaction: model.CompactionSupport{Explicit: true}, Execution: ExecutionOptions{ModelTimeout: 10 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	request := model.ModelRequest{Model: "m", Input: model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("task")}, model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("reply")})}
	result, err := a.CompactManual(context.Background(), "run", TaskOptions{ContextWindow: 4096}, request)
	if !errors.Is(err, context.DeadlineExceeded) || p.calls != 1 || len(p.requests) != 0 || result.Compacted {
		t.Fatalf("result=%v calls=%d error=%v", result.Compacted, p.calls, err)
	}
}

func TestEmptyProtocolRetainsDowngradeOnReload(t *testing.T) {
	p := &checkpointRequester{err: model.ErrCompactionUnsupported}
	p.responses = []*model.Response{subagentTextResponse("summary"), subagentTextResponse("another summary"), subagentTextResponse("done")}
	a, err := NewWithOptions(p, streamRegistry(t), AgentOptions{Provider: "host", Model: "m", Compaction: model.CompactionSupport{Explicit: true}})
	if err != nil {
		t.Fatal(err)
	}
	s := State{RunID: "session", ExecutionID: "task", AgentID: "lead", Provider: "host", Model: "m", Compaction: a.options.Compaction}
	s.ContextWindow = 20000
	s.ReserveOutputTokens = 512
	s.AutoCompact = true
	s.AutoCompactThreshold = .1
	s.History = *model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(strings.Repeat("first ", 2200))}, model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("ok")}, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("next")})
	s, _, ok, err := a.prepareCompaction(t.Context(), s, model.ModelRequest{Model: "m", Input: &s.History}, "threshold", false)
	if err != nil || !ok || s.Compaction.Available() || len(p.inputs) != 1 {
		t.Fatalf("downgrade: %v", err)
	}
	s.History.Items = append(s.History.Items, model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(strings.Repeat("again ", 3900))}, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("now")})
	restored, err := cloneJSON(s)
	if err != nil {
		t.Fatal(err)
	}
	step, err := a.requestModel(t.Context(), "2", restored)
	if err != nil || len(p.inputs) != 1 || len(p.requests) != 3 || step.State.Compaction.Available() || step.State.TaskError != "" {
		t.Fatalf("explicit=%d ordinary=%d err=%v task=%s", len(p.inputs), len(p.requests), err, step.State.TaskError)
	}
}
