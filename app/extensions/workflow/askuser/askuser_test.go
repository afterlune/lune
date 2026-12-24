package askuser

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestAskUserToolContractAndSuspension(t *testing.T) {
	def := ToolDefinition()
	if def.Name != "ask_user" {
		t.Fatalf("Name = %q, want ask_user", def.Name)
	}
	if def.Description != "Ask the user for clarification or decisions. The turn pauses until the user responds." {
		t.Fatalf("unexpected tool description: %q", def.Description)
	}
	ctx := publictool.WithInvocationID(context.Background(), "inv-42")
	res := (Tool{}).Run(ctx, json.RawMessage(`{"questions":[{"id":"q1","question":"Which env?","options":[{"label":"dev","description":"Local","recommended":true},{"label":"prod","description":"Live"}]}]}`))
	var suspend *publictool.SuspendError
	if !errors.As(res.Err, &suspend) {
		t.Fatalf("expected SuspendError, got %v", res.Err)
	}
	if suspend.Kind != WaitKind || suspend.WaitID != "inv-42" {
		t.Fatalf("unexpected suspend: %+v", suspend)
	}
	var qs []QuestionItem
	if err := json.Unmarshal(suspend.Metadata, &qs); err != nil || len(qs) != 1 || qs[0].ID != "q1" {
		t.Fatalf("unexpected metadata: %s err=%v", suspend.Metadata, err)
	}
	if err := ValidateAnswers(qs, []QuestionResponse{{QuestionID: "q1", Answer: "dev"}}); err != nil {
		t.Fatalf("ValidateAnswers: %v", err)
	}
	if err := ValidateAnswers(qs, []QuestionResponse{{QuestionID: "q1", Answer: "   "}}); err == nil {
		t.Fatal("expected error for blank answer")
	}
}

func TestAskUserDraftPersistence(t *testing.T) {
	store := storageMemory.NewSessionStore()
	mgr := NewManager(store)
	key := WaitKey{ExecutionID: "e1", RunID: "r1", InvocationID: "i1", CallID: "c1"}
	ctx := context.Background()

	if err := mgr.SaveDraft(ctx, "s1", key, Draft{
		CurrentQuestionID: "q1",
		Responses:         []DraftResponse{{QuestionID: "q1", SelectedOption: 1, Notes: "note"}},
	}); err != nil {
		t.Fatal(err)
	}
	raw, ok, err := mgr.GetDraft(ctx, "s1", key)
	if err != nil || !ok {
		t.Fatalf("GetDraft ok=%v err=%v", ok, err)
	}
	if !strings.Contains(string(raw), `"note"`) {
		t.Fatalf("unexpected draft payload: %s", raw)
	}
	req := Request{ExecutionID: key.ExecutionID, RunID: key.RunID, InvocationID: "another-invocation", CallID: key.CallID}
	if q := mgr.WithDraft(ctx, "s1", req); q.Draft != nil || len(q.DraftPayload) != 0 {
		t.Fatal("a repeated call ID inherited another invocation's draft")
	}
	if err := mgr.DeleteDraft(ctx, "s1", key); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := mgr.GetDraft(ctx, "s1", key); err != nil || ok {
		t.Fatalf("expected draft deleted: ok=%v err=%v", ok, err)
	}
}

func TestQuestionBatchRequiresUniqueIDsAndNonemptyContent(t *testing.T) {
	for _, input := range []string{
		`{"questions":[]}`,
		`{"questions":[{"id":"x","question":"Q","options":[]},{"id":"x","question":"Q2","options":[]}]}`,
		`{"questions":[{"id":"x","question":" ","options":[]}]}`,
		`{"questions":[{"id":"x","question":"Q","options":[{"label":" ","description":""}]}]}`,
		`{"questions":[{"id":"x","question":"Q","options":[{"label":"A","description":"","recommended":true},{"label":"B","description":"","recommended":true}]}]}`,
		`{"question":"legacy","options":[]}`,
	} {
		if _, err := ParseQuestions(json.RawMessage(input)); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
	got, err := ParseQuestions(json.RawMessage(`{"questions":[{"id":"one","question":"First?","options":[]},{"id":"two","question":"Second?","options":[{"label":"Yes","description":"Proceed","recommended":true}]}]}`))
	if err != nil || len(got) != 2 || got[1].ID != "two" || !got[1].Options[0].Recommended {
		t.Fatalf("batch=%#v, %v", got, err)
	}
	withoutRecommendation, err := ParseQuestions(json.RawMessage(`{"questions":[{"id":"q","question":"Q","options":[{"label":"A","description":""},{"label":"B","description":""}]}]}`))
	if err != nil || withoutRecommendation[0].Options[0].Recommended || withoutRecommendation[0].Options[1].Recommended {
		t.Fatalf("question without recommendation was not accepted: %#v, %v", withoutRecommendation, err)
	}
}

func TestAskUserQuestionAndOptionContract(t *testing.T) {
	var schema map[string]any
	if err := json.Unmarshal(ToolDefinition().Parameters, &schema); err != nil {
		t.Fatalf("decode ask_user schema: %v", err)
	}
	properties := schema["properties"].(map[string]any)
	questions := properties["questions"].(map[string]any)
	questionItem := questions["items"].(map[string]any)
	questionProperties := questionItem["properties"].(map[string]any)
	options := questionProperties["options"].(map[string]any)
	optionItem := options["items"].(map[string]any)
	optionProperties := optionItem["properties"].(map[string]any)
	if questions["minItems"] != float64(1) || questions["maxItems"] != nil || options["minItems"] != nil || options["maxItems"] != nil {
		t.Fatal("unexpected question or option bounds")
	}
	if !strings.Contains(options["description"].(string), "free-form") {
		t.Fatal("missing free-form behavior")
	}
	for _, phrase := range []string{"Prefer 1", "2-3", "1-5 words", "recommended option first", "Plan mode"} {
		if strings.Contains(string(ToolDefinition().Parameters), phrase) {
			t.Errorf("unexpected guidance: %s", phrase)
		}
	}
	recommended, ok := optionProperties["recommended"].(map[string]any)
	if !ok || recommended["type"] != "boolean" || !strings.Contains(recommended["description"].(string), "At most one") {
		t.Fatalf("ask_user option schema should include a boolean recommendation flag: %#v", optionProperties["recommended"])
	}
}
