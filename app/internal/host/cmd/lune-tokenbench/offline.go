package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
)

// The scripted provider only issues fixed file operations. Each next step
// requires evidence from the preceding tool, including the final reread.
// Leave usage unmeasured so replay cannot be mistaken for provider billing.
type replayProvider struct {
	before, after string
	step          int
}

func (*replayProvider) Name() string { return "offline" }
func (p *replayProvider) StreamResponse(ctx context.Context, req model.ModelRequest, profile model.ModelProfile, _ func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	return p.CreateResponse(ctx, req, profile)
}
func (p *replayProvider) CreateResponse(_ context.Context, req model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	if p.step > 0 {
		if req.Input == nil || len(req.Input.Items) == 0 {
			return nil, errors.New("missing tool output")
		}
		out, ok := req.Input.Items[len(req.Input.Items)-1].(model.InputFunctionCallOutput)
		if !ok || out.CallID != fmt.Sprint(p.step) {
			return nil, errors.New("unexpected tool output")
		}
		evidence, _ := json.Marshal(out.Output)
		expected := map[int]string{1: p.before, 3: p.after}[p.step]
		if expected != "" && !strings.Contains(string(evidence), expected) {
			return nil, errors.New("missing file evidence")
		}
	}
	p.step++
	var item model.ResponseOutputItem
	switch p.step {
	case 1, 2, 3:
		args := map[string]any{"path": "sample.go"}
		name := "read_file"
		if p.step == 2 {
			name = "edit_file"
			args["edits"] = []map[string]string{{"old_text": p.before, "new_text": p.after}}
		}
		raw, _ := json.Marshal(args)
		item = model.OutputFunctionCall{CallID: fmt.Sprint(p.step), Name: name, Arguments: string(raw)}
	case 4:
		item = model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: "verified"}}}
	default:
		return nil, errors.New("unexpected request")
	}
	return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{item}}, nil
}

func runOffline(output string, repeat int) error {
	profile := model.ModelProfile{Provider: "offline", Model: "script"}
	project := core.DefaultProjectConfig()
	project.Models.Providers = map[string]model.ProviderConfig{"offline": {Protocol: model.ProtocolResponses}}
	project.Models.Profiles = map[string]model.ModelProfile{"offline": profile}
	project.Models.DefaultProfile = "offline"
	data, err := json.Marshal(project)
	if err != nil {
		return err
	}
	report := benchmarkReport{Version: 1, Profile: "offline", Model: "script", Protocol: "replay", Provider: "offline", CreatedAt: time.Now().UTC()}
	for n := 1; n <= repeat; n++ {
		for _, fix := range []struct{ id, before, after string }{
			{"sum", "return a - b", "return a + b"},
			{"product", "return a + b", "return a * b"},
		} {
			file := func(body string) string { return "package sample\n\nfunc combine(a, b int) int { " + body + " }\n" }
			test := benchmarkCase{ID: fix.id, Input: "Implement " + fix.id + " and verify the result.", Files: map[string]string{"sample.go": file(fix.before)}, FilesMustContain: map[string][]string{"sample.go": {file(fix.after)}}, ResponseMustContain: []string{"verified"}}
			provider := &replayProvider{before: fix.before, after: fix.after}
			result, err := runCase(data, profile, "offline", "replay", test, nil, map[string]model.Provider{provider.Name(): provider})
			if err != nil {
				return err
			}
			result.Repeat = n
			result.Checks = append(result.Checks, checkResult{Description: "exact replay length", Passed: provider.step == 4 && result.RequestCount == 4})
			report.Cases = append(report.Cases, result)
		}
	}
	return writeReport(output, report)
}
