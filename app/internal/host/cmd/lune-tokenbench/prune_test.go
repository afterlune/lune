package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/tools"
)

func TestPruneNumberedPageInLongTurn(t *testing.T) {
	const args = `{"path":"source.txt","start_line":2,"limit":190}`
	files := map[string]string{"source.txt": strings.Repeat(strings.Repeat("a", 96)+"\r\n", 240)}
	root := t.TempDir()
	if err := installFiles(root, files); err != nil {
		t.Fatal(err)
	}
	page := (tools.ReadFileTool{Workspace: root}).Run(t.Context(), json.RawMessage(args))
	if page.Err != nil || !strings.Contains(page.Output, "more=true") {
		t.Fatal("missing tool page", page.Err)
	}
	p := trialCompactor{sources: files, pressure: true}
	call := model.InputFunctionCall{CallID: "one", Name: "read_file", Arguments: args}
	if !p.recoverable(call, page.Output) {
		t.Fatal("rejected exact tool output")
	}
	for _, bad := range []string{
		strings.Replace(page.Output, "2 | a", "2 | z", 1),
		strings.Replace(page.Output, "more=true", "more=false", 1),
		strings.Replace(page.Output, "line_truncated=false", "line_truncated=true", 1),
		page.Output + "extra",
	} {
		if p.recoverable(call, bad) {
			t.Fatal("accepted altered page")
		}
	}
	wrong := call
	wrong.Arguments = `{"path":"source.txt","start_line":3}`
	if p.recoverable(wrong, page.Output) {
		t.Fatal("accepted different start line")
	}
	input := model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("Keep this instruction.")},
		call, model.InputFunctionCallOutput{CallID: "one", Output: model.NewToolOutputText(page.Output)},
		model.InputFunctionCall{CallID: "two", Name: "command", Arguments: `{}`},
		model.InputFunctionCallOutput{CallID: "two", Output: model.NewToolOutputText("current result")})
	req := model.ModelRequest{Input: input}
	before, _ := json.Marshal(req)
	inputOpts := core.ContextCompactionRequest{Request: req, MeasuredInputTokens: 6300, Reason: "threshold",
		ContextWindow: pressureWindow, ReserveOutputTokens: pressureReserve, Ratio: pressureThreshold,
		Summarize: func(context.Context, model.ModelRequest) (string, error) {
			t.Fatal("unnecessary model call")
			return "", nil
		}}
	res, err := p.Compact(t.Context(), inputOpts)
	if err != nil || res.Strategy != "prune" || len(res.Items) != len(input.Items) || res.After >= res.Threshold {
		t.Fatalf("unexpected compaction: strategy=%s after=%d err=%v", res.Strategy, res.After, err)
	}
	for i, v := range input.Items {
		if reflect.DeepEqual(v, res.Items[i]) == (i == 2) {
			t.Fatalf("incorrect change to item %d", i)
		}
	}
	after, _ := json.Marshal(req)
	if string(after) != string(before) {
		t.Fatal("source history mutated")
	}
	t.Logf("numbered page: %d -> %d estimated tokens, zero summaries", res.Before, res.After)
}

func TestPruneStopsAtTargetAndPreservesPrefix(t *testing.T) {
	files := map[string]string{"first": strings.Repeat("a", 17000), "second": strings.Repeat("b", 26000)}
	var items []model.InputItem
	for _, name := range []string{"first", "second"} {
		items = append(items, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(name)},
			model.InputFunctionCall{CallID: name, Name: "read_file", Arguments: fmt.Sprintf(`{"path":%q}`, name)},
			model.InputFunctionCallOutput{CallID: name, Output: model.NewToolOutputText(files[name])})
	}
	items = append(items, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("current")})
	in := core.ContextCompactionRequest{Request: model.ModelRequest{Input: model.NewResponseInputItems(items...)},
		Reason: "threshold", ContextWindow: pressureWindow, ReserveOutputTokens: pressureReserve, Ratio: pressureThreshold,
		Summarize: func(context.Context, model.ModelRequest) (string, error) {
			t.Fatal("unexpected model call")
			return "", nil
		}}
	p := trialCompactor{pressure: true, sources: files}
	res, err := p.Compact(t.Context(), in)
	if err != nil || res.Strategy != "prune" || len(res.Items) != len(items) || !reflect.DeepEqual(res.Items[:5], items[:5]) || reflect.DeepEqual(res.Items[5], items[5]) {
		t.Fatal("changed an earlier read after reaching the target", err)
	}
	in.Request.Input = model.NewResponseInputItems(res.Items...)
	again, err := p.Compact(t.Context(), in)
	if err != nil || again.Compacted {
		t.Fatal("repeated compaction", err)
	}
}

func TestOldTextCompactorPreservesRecentEvidence(t *testing.T) {
	large := "first\n" + strings.Repeat("old evidence 界", 3800) + "\nlast"
	call := model.InputFunctionCall{CallID: "again", Name: "read_file", Arguments: `{"path":"note.txt"}`}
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
	result, err := (trialCompactor{sources: map[string]string{"note.txt": large}}).Compact(t.Context(), opts)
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
		if out.CallID != "again" || out.ID != "old" || !utf8.ValidString(text) || text != "first\n[Earlier read shortened. Use read_file on the same path for the lines you need.]\nlast" {
			t.Fatal("bad clipped text", len(text))
		}
	}
	after, _ := json.Marshal(request)
	if string(before) != string(after) {
		t.Fatal("original context changed")
	}
	original, _ := json.Marshal(request.Input)
	clipped, _ := json.Marshal(model.NewResponseInputItems(result.Items...))
	if !retainedReads(original, original) || retainedReads(original, clipped) {
		t.Fatal("transcript check confused the clipped view with the original")
	}
}

func TestPruneRequiresVerifiedSource(t *testing.T) {
	p := trialCompactor{sources: map[string]string{"file.txt": "saved", "rules.go": "saved", "format.go": "saved", "../file": "saved"}}
	for _, name := range []string{"file.txt", "rules.go", "format.go", "missing", "../file"} {
		call := model.InputFunctionCall{Name: "read_file", Arguments: fmt.Sprintf(`{"path":%q}`, name)}
		if p.recoverable(call, "saved") != (name == "file.txt") || p.recoverable(call, "older") {
			t.Fatal("wrong read eligibility", name)
		}
	}
}

func TestReplayRequiresOnlyMissingAuditEvidence(t *testing.T) {
	for _, tc := range []struct {
		task string
		turn int
		want string
	}{
		{"routing", 0, "audit-2.log"},
		{"audit-detail", 0, "audit-1.log"},
		{"restart", 0, "audit-2.log"},
		{"restart", 2, "audit-1.log"},
	} {
		t.Run(fmt.Sprintf("%s/turn-%d", tc.task, tc.turn+1), func(t *testing.T) {
			tasks, err := selectedScenarios(tc.task)
			if err != nil {
				t.Fatal(err)
			}
			task := tasks[0]
			var history model.ResponseInput
			if err := json.Unmarshal(task.History, &history); err != nil {
				t.Fatal(err)
			}
			for i, item := range history.Items {
				if out, ok := item.(model.InputFunctionCallOutput); ok {
					out.Output = model.NewToolOutputText("omitted")
					history.Items[i] = out
				}
			}
			if tc.turn > 0 {
				history.Items = append(history.Items, model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("verified step 2")})
			}
			history.Items = append(history.Items, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(task.Turns[tc.turn].Task)})
			p := scenarioReplay{scenario: task}
			p.begin(tc.turn)
			response, err := p.CreateResponse(t.Context(), model.ModelRequest{Input: &history}, model.ModelProfile{})
			if err != nil {
				t.Fatal(err)
			}
			call := response.Output[0].(model.OutputFunctionCall)
			if call.Name != "read_file" || !strings.Contains(call.Arguments, tc.want) || !strings.Contains(call.Arguments, `"limit":1`) {
				t.Fatal("missing bounded evidence read before editing")
			}
			want := 1
			if tc.task == "audit-detail" {
				want = 2
			}
			if len(p.requiredLines) != want {
				t.Fatalf("scheduled %d audit reads, expected %d", len(p.requiredLines), want)
			}
		})
	}
}

func TestReplayBindsRecoveredLineToFileAcrossTurns(t *testing.T) {
	tasks, err := selectedScenarios("audit-detail")
	if err != nil {
		t.Fatal(err)
	}
	task := tasks[0]
	path := "audit-1.log"
	line := strings.Split(task.Files[path], "\n")[auditContractLine-1]
	msg := model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(line)}
	call := model.InputFunctionCall{CallID: "same", Name: "read_file", Arguments: `{"path":"audit-2.log"}`}
	out := model.InputFunctionCallOutput{CallID: "same", Output: model.NewToolOutputText(numberedAudit(line) + "\n")}
	if hasAudit([]model.InputItem{msg, call, out}, path, line) {
		t.Fatal("accepted quoted text or evidence from another file")
	}
	call.Arguments = `{"path":"audit-1.log"}`
	out.Outcome.Kind = model.OutcomeFailure
	if hasAudit([]model.InputItem{call, out}, path, line) {
		t.Fatal("accepted failed read")
	}
	out.Outcome.Kind = model.OutcomeSuccess
	p := scenarioReplay{scenario: task}
	p.begin(0)
	if err := p.requireEvidence([]model.InputItem{call, out}); err != nil {
		t.Fatal(err)
	}
	if len(p.requiredLines) != 1 || !strings.Contains(p.calls[0].Arguments, "audit-2.log") {
		t.Fatal("re-read evidence that was already available")
	}
	p.begin(1)
	if err := p.requireEvidence(nil); err != nil || len(p.requiredLines) != 0 {
		t.Fatal("carried the lookup into an unrelated turn", err)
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
			items := []model.InputItem{model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(lead)}, model.InputFunctionCall{CallID: "x", Name: "read_file", Arguments: `{"path":"note.txt"}`}, out}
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
			var compactor trialCompactor
			if scenario != "disabled" {
				compactor.sources = map[string]string{"note.txt": large}
			}
			_, err := compactor.Compact(t.Context(), opts)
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
	result, err := (trialCompactor{sources: task.Files}).Compact(t.Context(), core.ContextCompactionRequest{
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
	req.Input.Items[len(req.Input.Items)-1] = model.InputFunctionCallOutput{CallID: call.CallID, Output: model.NewToolOutputText(numberedAudit("RELEASE CONTRACT 2: Supersedes the old fee. " + revisedFee))}
	if _, err := replay.CreateResponse(t.Context(), req, model.ModelProfile{}); err != nil {
		t.Fatal(err)
	}
	replay.begin(0)
	req.Input = model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("old")}, model.InputFunctionCallOutput{CallID: "old", Output: model.NewToolOutputText(task.Turns[0].Task)})
	if _, err := replay.CreateResponse(t.Context(), req, model.ModelProfile{}); err == nil {
		t.Fatal("tool output impersonated the latest instruction")
	}
}
