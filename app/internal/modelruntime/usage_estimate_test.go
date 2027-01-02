package modelruntime

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestDraftEstimatorMatchesWholeMessage(t *testing.T) {
	for _, suffix := range []string{"", "abc", "text\n> 中文", "📎a", "笔记.txt\n内容", strings.Repeat("a", 128<<10)} {
		for images := range 3 {
			estimate := DraftEstimator(suffix, images)
			for _, prompt := range []string{"", "1", "12", "123", "1234", "中\n", "中日한🙂", "a.。", ""} {
				parts := []model.ContentPart{model.InputText{Text: prompt + suffix}}
				for range images {
					parts = append(parts, model.InputImage{})
				}
				want := EstimateInputItemTokens(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageContentParts(parts...)})
				if got := estimate(prompt); got != want {
					t.Fatalf("prompt %q with %d suffix bytes and %d images: got %d, want %d", prompt, len(suffix), images, got, want)
				}
			}
		}
	}
}

func TestEstimateRawPortableItems(t *testing.T) {
	for _, item := range []model.InputItem{
		model.InputFunctionCall{CallID: "raw", Name: "write_file", Arguments: strings.Repeat("abc中", 1600)},
		model.InputFunctionCallOutput{CallID: "raw", Output: model.NewToolOutputText("response")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("response")},
	} {
		raw, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		other := model.UnknownInputItem{Raw: raw}
		if n := EstimateInputItemTokens(item); n == 0 || n != EstimateInputItemTokens(other) || AddedInputBudget([]model.InputItem{item}) != AddedInputBudget([]model.InputItem{other}) {
			t.Fatal("raw and typed costs differ")
		}
	}
}

func TestEstimateInputTokensCountsTextInstructionsAndToolSchemas(t *testing.T) {
	base := model.ModelRequest{
		Instructions: "Follow the project conventions.",
		Input: model.NewResponseInputItems(model.InputMessage{
			Role: model.RoleUser, Content: model.NewMessageText("Review the configuration flow."),
		}),
	}
	withoutTools := EstimateInputTokens(base)
	withTools := base
	withTools.Tools = []model.ResponseTool{model.FunctionTool{
		Name: "read_file", Description: "Read a project file.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
	}}
	if withoutTools == 0 || EstimateInputTokens(withTools) <= withoutTools {
		t.Fatalf("estimated tokens without/with tool schema = %d/%d", withoutTools, EstimateInputTokens(withTools))
	}
	chinese := model.ModelRequest{Input: model.NewResponseInputItems(model.InputMessage{
		Role: model.RoleUser, Content: model.NewMessageText("检查项目配置"),
	})}
	if got := EstimateInputTokens(chinese); got < 4 {
		t.Fatalf("Chinese text estimate = %d, want at least one token per Han character", got)
	}
}

func TestEstimateInputTokensExcludesImagesAndUnknownMultimodalItems(t *testing.T) {
	makeRequest := func(imagePayload string) model.ModelRequest {
		return model.ModelRequest{Input: model.NewResponseInputItems(
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageContentParts(
				model.InputText{Text: "What is in this picture?"},
				model.InputImage{ImageURL: "data:image/png;base64," + imagePayload},
			)},
			model.UnknownInputItem{Raw: json.RawMessage(`{"type":"input_audio","data":"` + strings.Repeat("a", len(imagePayload)) + `"}`)},
		)}
	}
	short := EstimateInputTokens(makeRequest("YQ=="))
	long := EstimateInputTokens(makeRequest(strings.Repeat("A", 1<<20)))
	if short == 0 || short != long {
		t.Fatalf("image/unknown payload length affected token estimate: short=%d long=%d", short, long)
	}
	textOnly := EstimateInputTokens(model.ModelRequest{Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageContentParts(model.InputText{Text: "What is in this picture?"})},
	)})
	lowDetail := EstimateInputTokens(model.ModelRequest{Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageContentParts(
			model.InputText{Text: "What is in this picture?"},
			model.InputImage{ImageURL: "data:image/png;base64,YQ==", Detail: "low"},
		)},
	)})
	if lowDetail <= textOnly || short <= lowDetail {
		t.Fatalf("image token budget unexpected: textOnly=%d lowDetail=%d autoDetail=%d", textOnly, lowDetail, short)
	}
	withAudio := EstimateInputTokens(model.ModelRequest{Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageContentParts(
			model.InputAudio{Data: strings.Repeat("A", 1024), Format: "wav"},
		)},
	)})
	if withAudio < 256 || withAudio > 16384 {
		t.Fatalf("audio token estimate = %d, want [256, 16384]", withAudio)
	}
}

func TestEstimateInputTokensIncludesFunctionCallOutputText(t *testing.T) {
	base := model.ModelRequest{Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("Inspect this.")},
	)}
	withOutput := model.ModelRequest{Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("Inspect this.")},
		model.InputFunctionCallOutput{CallID: "call-1", Output: model.NewToolOutputText(strings.Repeat("workspace result ", 40))},
	)}
	if EstimateInputTokens(withOutput) <= EstimateInputTokens(base) {
		t.Fatalf("tool output did not increase the estimate: base=%d with output=%d", EstimateInputTokens(base), EstimateInputTokens(withOutput))
	}
}

func TestCheckpointBudgetAndReplay(t *testing.T) {
	raw := `{"status":"completed","output":[{"type":"compaction","id":"checkpoint","encrypted_content":"opaque","future_state":{"n":42}}]}`
	var result model.ModelResponse
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err)
	}
	items, err := AppendResponseHistory(nil, &result)
	if err != nil || len(items) != 1 || EstimateInputItemTokens(items[0]) == 0 || AddedInputBudget(items) <= 16 {
		t.Fatal("opaque state missing from estimate")
	}
	encoded, _ := json.Marshal(items)
	if !strings.Contains(string(encoded), `"future_state":{"n":42}`) {
		t.Fatal("provider fields dropped on replay")
	}
}

func TestNativeContextCost(t *testing.T) {
	measure := func(items ...model.InputItem) int64 {
		return EstimateInputTokens(model.ModelRequest{Input: model.NewResponseInputItems(items...)})
	}
	native := model.ProviderContext{Protocol: "cursor", Payload: json.RawMessage(`{"data":"` + strings.Repeat("z", 100000) + `"}`)}
	raw, err := json.Marshal(native)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []model.InputItem{native, &native, model.UnknownInputItem{Raw: raw}} {
		if measure(item) < 25000 || EstimateInputItemTokens(item) != measure(item) || AddedInputBudget([]model.InputItem{item}) < 100000 {
			t.Fatal("unpriced native payload")
		}
	}
	native.ItemCount = 1
	for _, size := range []int{100, 150000} {
		fallback := model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(strings.Repeat("x", size))}
		if got, want := measure(native, fallback), max(measure(native), measure(fallback)); got != want {
			t.Fatalf("paired cost %d want %d", got, want)
		}
		if got, want := AddedInputBudget([]model.InputItem{native, fallback}), max(AddedInputBudget([]model.InputItem{native}), AddedInputBudget([]model.InputItem{fallback}))+16; got != want {
			t.Fatalf("reservation %d want %d", got, want)
		}
	}
}
