package contextengine

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func TestPlanLocalCompactionRetainsRecentTurns(t *testing.T) {
	var items []model.InputItem
	for index := 0; index < 6; index++ {
		items = append(items,
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("user turn")},
			model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(strings.Repeat("detail ", 400))},
		)
	}
	request := model.ModelRequest{Input: model.NewResponseInputItems(items...)}
	plan, err := PlanLocal(request, 6000, 0)
	if err != nil {
		t.Fatalf("planLocalCompaction: %v", err)
	}
	if plan.Turns == 0 || len(plan.Head) == 0 {
		t.Fatalf("expected a compactable head, got turns=%d head=%d", plan.Turns, len(plan.Head))
	}
	if plan.Turns >= 6 {
		t.Fatalf("retained tail is the whole history: turns=%d", plan.Turns)
	}
	firstTail, ok := plan.Tail[0].(model.InputMessage)
	if !ok || firstTail.Role != model.RoleUser {
		t.Fatalf("retained tail does not start at a user turn: %#v", plan.Tail[0])
	}
}

func TestPlanLocalCompactionTailBudgetUsesCurrentInputSize(t *testing.T) {
	var items []model.InputItem
	for turn := 0; turn < 40; turn++ {
		items = append(items,
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("request")},
			model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(strings.Repeat("detail ", 500))},
		)
	}
	request := model.ModelRequest{Input: model.NewResponseInputItems(items...)}
	before := modelruntime.EstimateInputTokens(request)
	plan, err := PlanLocal(request, 2_000_000, before)
	if err != nil {
		t.Fatalf("planLocalCompaction: %v", err)
	}
	if RangeTokens(plan.Tail) >= before/2 {
		t.Fatalf("retained tail is %d/%d tokens despite a much larger model window", RangeTokens(plan.Tail), before)
	}
}

func TestSummaryCutsIgnoreUnrequestedRepeats(t *testing.T) {
	var items []model.InputItem
	for range 100 {
		items = append(items, model.InputFunctionCall{CallID: "a"}, model.InputFunctionCallOutput{CallID: "a"})
	}
	items = append(items, model.InputFunctionCall{CallID: "b"}, model.InputFunctionCall{CallID: "a"}, model.InputFunctionCallOutput{CallID: "a"}, model.InputFunctionCallOutput{CallID: "b"})
	_, boundaries, err := SummaryCuts(items, []SummaryTarget{{Index: 202, ID: "a"}})
	if err != nil || fmt.Sprint(boundaries) != "[200 204]" {
		t.Fatal(boundaries, err)
	}
}

func TestIntraTurnCompactionNeverSeparatesNativeContinuation(t *testing.T) {
	items := []model.InputItem{
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("continue")},
		model.InputFunctionCall{CallID: "a", Name: "read"},
		model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputText("first")},
		model.ProviderContext{Protocol: "gemini-native", ItemCount: 2, Payload: json.RawMessage(`{}`)},
		model.InputReasoning{ID: "thinking"},
		model.InputFunctionCall{CallID: "b", Name: "read"},
		model.InputFunctionCallOutput{CallID: "b", Output: model.NewToolOutputText(strings.Repeat("x", 4000))},
	}
	prefix, head, tail, ok := planIntraTurnSplit(items, 0, 1)
	if !ok || len(prefix) != 1 || len(head) != 2 || len(tail) != 4 {
		t.Fatalf("split native group: %d,%d,%d", len(prefix), len(head), len(tail))
	}
	if _, _, err := SummaryCuts(tail[:1], nil); err == nil {
		t.Fatal("accepted truncated native item group")
	}
}
