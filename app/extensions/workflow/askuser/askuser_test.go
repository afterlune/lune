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
	for _, phrase := range []string{
		"clarification", "decisions", "plain text", "Plan mode",
		"vague, ambiguous", "new decision, tradeoff, risk, or requirement", "inspection",
	} {
		if !strings.Contains(def.Description, phrase) {
			t.Fatalf("ask_user description missing %q", phrase)
		}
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

func TestAskUserOptionDescriptionSchemaRequestsBriefText(t *testing.T) {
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
	questionsDescription := questions["description"].(string)
	if !strings.Contains(strings.ToLower(questionsDescription), "prefer 1") || !strings.Contains(strings.ToLower(questionsDescription), "exceed 3") {
		t.Fatalf("ask_user questions schema should bound question count, got %q", questionsDescription)
	}
	optionsDescription := options["description"].(string)
	for _, term := range []string{"2-3", "mutually exclusive", "recommended option first", "free-form"} {
		if !strings.Contains(strings.ToLower(optionsDescription), term) {
			t.Fatalf("ask_user options description %q is missing %q", optionsDescription, term)
		}
	}
	if !strings.Contains(strings.ToLower(optionProperties["description"].(map[string]any)["description"].(string)), "brief phrase") {
		t.Fatal("ask_user option description schema should request concise text")
	}
	if !strings.Contains(strings.ToLower(optionProperties["label"].(map[string]any)["description"].(string)), "1-5 words") {
		t.Fatal("ask_user option label schema should bound label length")
	}
	recommended, ok := optionProperties["recommended"].(map[string]any)
	if !ok || recommended["type"] != "boolean" {
		t.Fatalf("ask_user option schema should include a boolean recommendation flag: %#v", optionProperties["recommended"])
	}
}
