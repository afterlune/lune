package agentloop

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func TestToolRoundLimitsAndHistory(t *testing.T) {
	for _, tt := range []struct {
		name                string
		limit               int
		selectFirst, second bool
		wantCalls           int
		limited             bool
	}{
		{"unlimited", 0, false, true, 2, false},
		{"answer at boundary", 1, false, false, 1, false},
		{"over limit", 1, false, true, 1, true},
		{"selector counts", 1, true, false, 0, true},
		{"selected tool", 2, true, false, 1, false},
		{"negative", -1, false, false, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			read := &recordingTool{}
			reg := toolRegistration(read, modelruntime.ToolCategory{Name: "files", Description: "Workspace files."}, publictool.PermissionWorkspaceRead, true)
			reg.Metadata.AlwaysVisible = !tt.selectFirst
			registry, err := tool.NewRegistry(reg)
			if err != nil {
				t.Fatal(err)
			}
			defer registry.Close()
			requester := &scriptedRequester{}
			add := func(call model.OutputFunctionCall) {
				requester.responses = append(requester.responses, &model.Response{Status: "completed", Output: []model.ResponseOutputItem{call}})
			}
			if tt.selectFirst {
				add(model.OutputFunctionCall{Name: modelruntime.CategorySelectorName, CallID: "select", Arguments: `{"category":"files","tools":[]}`})
			}
			add(streamReadCall("one"))
			if tt.second {
				add(streamReadCall("two"))
			}
			requester.responses = append(requester.responses, mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`))
			agent, err := newTestAgent(requester, registry)
			if err != nil {
				t.Fatal(err)
			}
			prior := model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("previous")})
			result, err := agent.startTestTurn(t.Context(), "round", prior, model.NewResponseInputText("read"), TaskOptions{MaxToolRounds: tt.limit}, newTestStore(), Options{})
			if tt.limit < 0 {
				if err == nil || len(requester.requests) != 0 {
					t.Fatal("negative limit reached provider")
				}
				return
			}
			if err != nil || result.Final == nil {
				t.Fatal(err, result.Status)
			}
			if read.calls != tt.wantCalls || strings.Contains(result.Final.TaskError, "maximum tool-call rounds") != tt.limited || !tt.limited && result.Final.TaskError != "" {
				t.Fatalf("calls=%d error=%q", read.calls, result.Final.TaskError)
			}
			first := strings.Join(toolNames(requester.requests[0].Tools), ",")
			if (!tt.selectFirst && first != "read_file") || (tt.selectFirst && first != modelruntime.CategorySelectorName) {
				t.Fatalf("visible tools: %s", first)
			}
			last := requester.requests[len(requester.requests)-1]
			encoded, err := json.Marshal(last.Input)
			if err != nil || strings.Count(string(encoded), "previous") != 1 {
				t.Fatalf("original history lost or duplicated: %s, %v", encoded, err)
			}
			var outputs int
			for _, item := range last.Input.Items {
				if _, ok := item.(model.InputFunctionCallOutput); ok {
					outputs++
				}
			}
			if outputs != len(requester.requests)-1 || len(last.Input.Items) < 2+2*outputs {
				t.Fatalf("incomplete history: %d outputs for %d requests", outputs, len(requester.requests))
			}
		})
	}
}

func TestCompactionPreservesAcceptedCallIDs(t *testing.T) {
	var a Agent
	call := streamReadCall("old")
	state := State{SeenCallIDs: map[string]bool{"old": true}}
	state.History = *model.NewResponseInputItems(model.InputFunctionCall{CallID: call.CallID, Name: call.Name, Arguments: call.Arguments})
	state, _, ok, err := a.applyCompactionResult(t.Context(), state, model.ModelRequest{}, "limit", CompactionResult{Backend: "local", Compacted: true, Items: []model.InputItem{model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("summary")}}})
	if err != nil || !ok {
		t.Fatal(err)
	}
	response := &model.Response{Status: "completed", Output: []model.ResponseOutputItem{call}}
	step, err := a.handleModelResponse(t.Context(), state, model.ModelRequest{}, response, nil, 0, false)
	if err != nil || !step.Completed || !strings.Contains(step.State.TaskError, "duplicate") {
		t.Fatalf("duplicate accepted after compaction: %v %q", err, step.State.TaskError)
	}
}
