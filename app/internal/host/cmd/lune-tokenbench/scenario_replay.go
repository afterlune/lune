package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// The replay drives ordinary file and command tools through the host. It
// supplies no billed usage and must never qualify a strategy for promotion.
type scenarioReplay struct {
	scenario   scenario
	turn, step int
	calls      []model.OutputFunctionCall
}

func (p *scenarioReplay) Name() string { return "offline" }

func (p *scenarioReplay) begin(index int) {
	p.turn, p.step, p.calls = index, 0, nil
	add := func(name string, args map[string]any) {
		raw, _ := json.Marshal(args)
		p.calls = append(p.calls, model.OutputFunctionCall{CallID: fmt.Sprint(len(p.calls) + 1), Name: name, Arguments: string(raw)})
	}
	test := func() { add("command", map[string]any{"command": "go test ./...", "timeout_ms": 60000}) }
	if p.scenario.ID == "durations" && index == 0 {
		test()
	}
	write := func(name, content string) {
		if content != "" {
			add("read_file", map[string]any{"path": name})
			add("write_file", map[string]any{"path": name, "content": content})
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
	respond := func(text string) *model.ModelResponse {
		return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: text}}}}}
	}
	if req.Input == nil || len(req.Input.Items) == 0 {
		return nil, errors.New("missing replay history")
	}
	if modelruntime.UsagePurposeFromContext(ctx) == modelruntime.UsagePurposeCompaction {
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
		encoded, _ := json.Marshal(req.Input)
		if p.turn > 0 && !strings.Contains(string(encoded), fmt.Sprintf("verified step %d", p.turn)) {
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
	}
	if p.step == len(p.calls) {
		return respond(fmt.Sprintf("verified step %d", p.turn+1)), nil
	}
	p.step++
	return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{p.calls[p.step-1]}}, nil
}
