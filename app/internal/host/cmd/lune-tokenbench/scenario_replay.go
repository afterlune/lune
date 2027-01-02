package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// The replay drives ordinary file and command tools through the host. It
// supplies no billed usage and must never qualify a strategy for promotion.
type scenarioReplay struct {
	meter      *replayMeter
	scenario   scenario
	turn, step int
	answer     string
	calls      []model.OutputFunctionCall
}

func (p *scenarioReplay) Name() string { return "offline" }

func (p *scenarioReplay) add(name string, args map[string]any) {
	raw, _ := json.Marshal(args)
	p.calls = append(p.calls, model.OutputFunctionCall{CallID: fmt.Sprint(len(p.calls) + 1), Name: name, Arguments: string(raw)})
}

// The reference solution exercises actual reads, writes, verification reads
// and host receipts. No answer key or expected delta enters a live request.
func projectReplay(task benchmarkCase) *scenarioReplay {
	replay := &scenarioReplay{scenario: scenario{ID: task.ID, Turns: []milestone{{Task: task.Input}}}, answer: task.ResponseExact}
	for _, name := range slices.Sorted(maps.Keys(task.Files)) {
		replay.add("read_file", map[string]any{"path": name})
	}
	for _, name := range slices.Sorted(maps.Keys(task.FilesExact)) {
		replay.add("write_file", map[string]any{"path": name, "content": task.FilesExact[name]})
		replay.add("read_file", map[string]any{"path": name})
	}
	return replay
}

func (p *scenarioReplay) begin(index int) {
	p.turn, p.step, p.calls = index, 0, nil
	if p.scenario.recall() {
		return
	}
	if p.scenario.ID == "overview" {
		p.answer = p.scenario.Turns[index].Want
		for _, file := range [][]string{nil, {"README.md", "api.py"}, {"settings.py", "rates.py"}, {"check.py"}, {"release.log"}, nil}[index] {
			p.add("read_file", map[string]any{"path": file, "limit": 500})
			if file == "release.log" {
				p.add("read_file", map[string]any{"path": file, "start_line": 501, "limit": 500})
			}
		}
		if index == 1 {
			p.add("command", map[string]any{"command": "git status --porcelain"})
		}
		return
	}
	test := func() { p.add("command", map[string]any{"command": "go test ./...", "timeout_ms": 60000}) }
	if p.scenario.ID == "durations" && index == 0 {
		test()
	}
	write := func(name, content string) {
		if content != "" {
			p.add("read_file", map[string]any{"path": name})
			p.add("write_file", map[string]any{"path": name, "content": content})
		}
	}
	step := p.scenario.Turns[index]
	write("rules.go", step.Solution)
	write("format.go", step.Format)
	test()
}

func (p *scenarioReplay) StreamResponse(ctx context.Context, req model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	return p.CreateResponse(ctx, req, profile)
}

func (p *scenarioReplay) CreateResponse(ctx context.Context, req model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	if p.meter != nil {
		if err := p.meter.observe(ctx, p.turn+1, req); err != nil {
			return nil, err
		}
	}
	respond := func(text string) *model.ModelResponse {
		return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: text}}}}}
	}
	if req.Input == nil || len(req.Input.Items) == 0 {
		return nil, errors.New("missing replay history")
	}
	if modelruntime.UsagePurposeFromContext(ctx) == modelruntime.UsagePurposeCompaction {
		if p.scenario.ID == "overview" {
			var ids []string
			b, _ := json.Marshal(req.Input)
			summary := "Examined parcel sources."
			if strings.Contains(string(b), "violet-72") {
				summary += " Release violet-72."
			}
			last, ok := req.Input.Items[len(req.Input.Items)-1].(model.InputMessage)
			if ok && last.Content.Text != nil {
				if _, text, found := strings.Cut(*last.Content.Text, "Requested call IDs: "); found {
					if err := json.NewDecoder(strings.NewReader(text)).Decode(&ids); err != nil {
						return nil, err
					}
					results := map[string]string{}
					for _, id := range ids {
						results[id] = summary
					}
					payload, _ := json.Marshal(map[string]any{"handoff": summary, "tool_results": results})
					summary = string(payload)
				}
			}
			return respond(summary), nil
		}
		var contracts []string
		for _, item := range req.Input.Items {
			var text string
			switch v := item.(type) {
			case model.InputFunctionCallOutput:
				if v.Output.Text != nil {
					text = *v.Output.Text
				}
			case model.InputMessage:
				if v.Content.Text != nil {
					text = *v.Content.Text
				}
			}
			for _, line := range strings.Split(text, "\n") {
				if strings.HasPrefix(line, "RELEASE CONTRACT ") {
					contracts = append(contracts, line)
				}
			}
		}
		return respond("Reviewed the historical audits.\n" + strings.Join(contracts, "\n")), nil
	}
	if p.step == 0 {
		// A tool can quote the task. Only user messages establish the latest instruction.
		var latest string
		for _, item := range req.Input.Items {
			if message, ok := item.(model.InputMessage); ok && message.Role == model.RoleUser {
				if message.Content.Text != nil {
					latest = *message.Content.Text
				} else {
					latest = ""
					for _, part := range message.Content.Parts {
						if text, ok := part.(model.InputText); ok {
							latest += text.Text
						}
					}
				}
			}
		}
		if !strings.Contains(latest, p.scenario.Turns[p.turn].Task) {
			return nil, errors.New("latest user instruction missing from replay")
		}
		encoded, err := json.Marshal(req.Input)
		if err != nil {
			return nil, err
		}
		if p.scenario.recall() {
			for _, part := range strings.Split(retentionFacts, "|") {
				if !strings.Contains(string(encoded), part) {
					return respond("unknown"), nil
				}
			}
			return respond(retentionFacts), nil
		}
		if p.scenario.ID == "rate-revision" && !strings.Contains(string(encoded), revisedFee) {
			// A clipped audit may omit the decision in its middle. Re-read
			// only the relevant source line and require evidence before editing.
			read := model.OutputFunctionCall{CallID: "check_fee", Name: "read_file", Arguments: fmt.Sprintf(`{"path":"audit-2.log","start_line":%d,"limit":1}`, auditContractLine)}
			p.calls = append([]model.OutputFunctionCall{read}, p.calls...)
		}
		if p.scenario.ID == "overview" && p.turn == 5 && !strings.Contains(string(encoded), "violet-72") {
			return nil, errors.New("lost release identifier")
		}
		if p.scenario.ID != "overview" && p.turn > 0 && !strings.Contains(string(encoded), fmt.Sprintf("verified step %d", p.turn)) {
			return nil, errors.New("missing previous turn in replay")
		}
	} else {
		prev := p.calls[p.step-1]
		items := req.Input.Items
		if len(items) < 2 {
			return nil, errors.New("missing replay exchange")
		}
		r, ok := items[len(items)-1].(model.InputFunctionCallOutput)
		// Responses can rename a repeated ID on both sides of the pair.
		// Verify the actual exchange presented to this provider.
		call := items[len(items)-2]
		if v, raw := call.(model.UnknownInputItem); raw {
			decoded, err := model.DecodeInputItem(v.Raw)
			if err != nil {
				return nil, err
			}
			call = decoded
		}
		original, paired := call.(model.InputFunctionCall)
		if !ok || !paired || original.Name != prev.Name || original.Arguments != prev.Arguments || r.CallID == "" || r.CallID != original.CallID || r.Output.Text == nil || strings.HasPrefix(*r.Output.Text, "Error:") {
			return nil, fmt.Errorf("missing or failed replay %s", prev.Name)
		}
		if prev.CallID == "check_fee" && !strings.Contains(*r.Output.Text, revisedFee) {
			return nil, errors.New("could not recover the latest fee from the audit")
		}
		if prev.Name == "command" {
			var page tool.CommandOutput
			if json.Unmarshal([]byte(*r.Output.Text), &page) != nil || page.Command.ExitCode == nil {
				return nil, errors.New("missing command exit status in replay")
			}
			expectedFailure := p.scenario.ID == "durations" && p.turn == 0 && p.step == 1
			if expectedFailure {
				if *page.Command.ExitCode == 0 || page.Command.Status != tool.CommandFailed {
					return nil, errors.New("expected an initial failing test")
				}
			} else if *page.Command.ExitCode != 0 || page.Command.Status != tool.CommandSucceeded {
				return nil, errors.New("replay could not verify the change")
			}
		}
	}
	if p.step == len(p.calls) {
		if p.answer != "" {
			return respond(p.answer), nil
		}
		return respond(fmt.Sprintf("verified step %d", p.turn+1)), nil
	}
	p.step++
	return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{p.calls[p.step-1]}}, nil
}
