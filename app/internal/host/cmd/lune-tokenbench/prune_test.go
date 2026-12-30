package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
)

func TestOldTextCompactorPreservesRecentEvidence(t *testing.T) {
	large := "first\n" + strings.Repeat("old evidence 界", 4300) + "\nlast"
	call := model.InputFunctionCall{CallID: "again", Name: "read_file", Arguments: "{}"}
	request := model.ModelRequest{Model: "test", Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("keep my constraints")},
		call, model.InputFunctionCallOutput{CallID: call.CallID, ID: "old", Output: model.NewToolOutputText(large)},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("current")},
		call, model.InputFunctionCallOutput{CallID: call.CallID, ID: "new", Output: model.NewToolOutputText("latest")},
	)}
	before, _ := json.Marshal(request)
	opts := core.ContextCompactionRequest{Request: request, Reason: "threshold", ContextWindow: 30000, Ratio: 0.4}
	opts.Summarize = func(context.Context, model.ModelRequest) (string, error) {
		t.Fatal("unexpected model call")
		return "", nil
	}
	result, err := (trialCompactor{true}).Compact(t.Context(), opts)
	if err != nil || !result.Compacted || result.Strategy != "prune" || result.After > result.Before/2 || len(result.Items) != len(request.Input.Items) {
		t.Fatal(result.Strategy, err)
	}
	for i, item := range result.Items {
		if i != 2 {
			if !reflect.DeepEqual(item, request.Input.Items[i]) {
				t.Fatal("unrelated item changed", i)
			}
			continue
		}
		out := item.(model.InputFunctionCallOutput)
		text := *out.Output.Text
		if out.CallID != "again" || out.ID != "old" || !utf8.ValidString(text) || !strings.Contains(text, "[Middle of earlier tool output omitted]") || !strings.HasPrefix(text, "first") || !strings.HasSuffix(text, "last") || len(text) > 2100 {
			t.Fatal("bad clipped text", len(text))
		}
	}
	after, _ := json.Marshal(request)
	if string(before) != string(after) {
		t.Fatal("original context changed")
	}
}

func TestOldTextCompactorFallsBackWithoutMutation(t *testing.T) {
	for _, scenario := range []string{"below-target", "media", "manual", "overflow", "background", "disabled", "recent"} {
		t.Run(scenario, func(t *testing.T) {
			large := strings.Repeat("full text\n", 1850)
			out := model.InputFunctionCallOutput{CallID: "x", Output: model.NewToolOutputText(large)}
			opts := core.ContextCompactionRequest{Reason: "threshold", ContextWindow: 40000, Ratio: .1}
			lead := "first"
			if scenario == "media" {
				out.Output = model.NewToolOutputParts(model.InputText{Text: large}, model.InputImage{ImageURL: "data:image/png;base64,AA=="})
			}
			if scenario == "below-target" {
				lead = strings.Repeat("keep me ", 3000)
			}
			if scenario == "manual" || scenario == "overflow" || scenario == "background" {
				opts.Force = true
				opts.Reason = scenario
			}
			items := []model.InputItem{model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(lead)}, model.InputFunctionCall{CallID: "x", Name: "read_file", Arguments: "{}"}, out}
			if scenario != "recent" {
				items = append(items, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("current")})
			}
			req := model.ModelRequest{Input: model.NewResponseInputItems(items...)}
			before, _ := json.Marshal(req)
			sentinel := errors.New("summary called")
			opts.Request = req
			opts.Summarize = func(_ context.Context, r model.ModelRequest) (string, error) {
				if v, ok := r.Input.Items[2].(model.InputFunctionCallOutput); !ok || !reflect.DeepEqual(v, out) {
					t.Fatal("fallback summarized altered evidence")
				}
				return "", sentinel
			}
			_, err := (trialCompactor{scenario != "disabled"}).Compact(t.Context(), opts)
			if !errors.Is(err, sentinel) {
				t.Fatal("expected unmodified fallback", err)
			}
			after, _ := json.Marshal(req)
			if string(before) != string(after) {
				t.Fatal("mutated source")
			}
		})
	}
}

func TestRevisedFeeNeedsCurrentEvidence(t *testing.T) {
	var task scenario
	for _, candidate := range longScenarios() {
		if candidate.ID == "rate-revision" {
			task = candidate
			break
		}
	}
	if !task.Restart {
		t.Fatal("rate revision must include a restart")
	}
	var history model.ResponseInput
	if err := json.Unmarshal(task.History, &history); err != nil {
		t.Fatal(err)
	}
	current := model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(task.Turns[0].Task)}
	history.Items = append(history.Items, current)
	req := model.ModelRequest{Model: "offline", Input: &history}
	result, err := (trialCompactor{prune: true}).Compact(t.Context(), core.ContextCompactionRequest{
		Request: req, Reason: "threshold", ContextWindow: pressureWindow, ReserveOutputTokens: pressureReserve, Ratio: pressureThreshold,
		Summarize: func(context.Context, model.ModelRequest) (string, error) {
			t.Fatal("expected clipping")
			return "", nil
		},
	})
	if err != nil || result.Strategy != "prune" {
		t.Fatal("fixture did not trigger pruning", err)
	}
	replay := scenarioReplay{scenario: task}
	replay.begin(0)
	req.Input = model.NewResponseInputItems(result.Items...)
	first, err := replay.CreateResponse(t.Context(), req, model.ModelProfile{})
	if err != nil {
		t.Fatal(err)
	}
	read, ok := first.Output[0].(model.OutputFunctionCall)
	if !ok || read.Name != "read_file" || !strings.Contains(read.Arguments, "audit-2.log") {
		t.Fatal("changed files without consulting the latest audit")
	}
	call := model.InputFunctionCall{Name: read.Name, Arguments: read.Arguments, CallID: read.CallID}
	req.Input.Items = append(req.Input.Items, call, model.InputFunctionCallOutput{CallID: call.CallID, Output: model.NewToolOutputText("The flat fee is 12 cents.")})
	if _, err := replay.CreateResponse(t.Context(), req, model.ModelProfile{}); err == nil {
		t.Fatal("stale fee accepted")
	}
	req.Input.Items[len(req.Input.Items)-1] = model.InputFunctionCallOutput{CallID: call.CallID, Output: model.NewToolOutputText(revisedFee)}
	if _, err := replay.CreateResponse(t.Context(), req, model.ModelProfile{}); err != nil {
		t.Fatal(err)
	}
	replay.begin(0)
	req.Input = model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("old")}, model.InputFunctionCallOutput{CallID: "old", Output: model.NewToolOutputText(task.Turns[0].Task)})
	if _, err := replay.CreateResponse(t.Context(), req, model.ModelProfile{}); err == nil {
		t.Fatal("tool output impersonated the latest instruction")
	}
}
