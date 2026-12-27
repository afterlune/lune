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

type edit struct {
	Old string `json:"old_text"`
	New string `json:"new_text"`
}

type editTask struct {
	id, instruction, before, after string
	edits                          []edit
	reject, retry                  bool
}

func editTasks() []editTask {
	var tasks []editTask
	add := func(id, goal, before, after string, edits ...edit) {
		tasks = append(tasks, editTask{id: id, instruction: goal, before: before, after: after, edits: edits, reject: before == after})
	}
	add("sum", "Fix sum to add both arguments.", "package p\nfunc sum(a,b int) int { return a-b }\n", "package p\nfunc sum(a,b int) int { return a+b }\n", edit{"a-b", "a+b"})
	add("product", "Fix product to multiply both arguments.", "package p\nfunc product(a,b int) int { return a+b }\n", "package p\nfunc product(a,b int) int { return a*b }\n", edit{"a+b", "a*b"})
	add("batch", "Change width to 80 and height to 40.", "const width = 20\nconst height = 10\n", "const width = 80\nconst height = 40\n", edit{"height = 10", "height = 40"}, edit{"width = 20", "width = 80"})
	add("delete", "Remove the obsolete comment line.", "// obsolete\npackage p\n", "package p\n", edit{"// obsolete\n", ""})
	add("bom", "Rename the package to demo.", "\ufeffpackage p\n", "\ufeffpackage demo\n", edit{"package p", "package demo"})
	add("crlf", "Rename both a and b to x and y.", "var a int\r\nvar b int\r\n", "var x int\r\nvar y int\r\n", edit{"var a int\nvar b int", "var x int\nvar y int"})
	add("mixed", "Change x to 2 and y to 3.", "package p\nvar x = 1\r\nvar y = 2\r\n", "package p\nvar x = 2\r\nvar y = 3\r\n", edit{"var x = 1\nvar y = 2", "var x = 2\nvar y = 3"})
	add("eof", "Set x to 10 with no trailing newline.", "const x = 5", "const x = 10", edit{"5", "10"})
	add("swap", "Swap the values assigned to a and b.", "a := 1\nb := 2\n", "a := 2\nb := 1\n", edit{"1", "2"}, edit{"2", "1"})
	add("overwrite", "Replace the complete file with exactly package demo followed by a newline.", "package p\n", "package demo\n")
	add("retry", "Change only b to 2.", "a := 1\nb := 1\n", "a := 1\nb := 2\n", edit{"b := 1", "b := 2"})
	tasks[len(tasks)-1].retry = true
	add("ambiguous", "Reject a non-unique match.", "aaa", "aaa", edit{"aa", "z"})
	add("overlap", "Reject overlapping replacements.", "abc", "abc", edit{"ab", "x"}, edit{"bc", "y"})
	add("rollback", "Reject the whole batch when one target is missing.", "a := 1", "a := 1", edit{"a", "b"}, edit{"missing", "x"})
	return tasks
}

func (task editTask) benchmarkCase() benchmarkCase {
	return benchmarkCase{ID: task.id, Input: task.instruction + " Edit only sample.go. Preserve all other bytes and verify the result.", Files: map[string]string{"sample.go": task.before, "keep.txt": "unchanged\n"}, FilesExact: map[string]string{"sample.go": task.after}}
}

// Replay fixed operations against real file tools. Leave usage unmeasured.
type replayProvider struct {
	task editTask
	step int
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
		if out.Output.Text == nil || out.Private.Key != "" {
			return nil, errors.New("invalid replay result")
		}
		text := *out.Output.Text
		failed := strings.HasPrefix(text, "Error:")
		if failed != (p.step == 2 && (p.task.reject || p.task.retry)) {
			return nil, errors.New("unexpected tool outcome")
		}
		if p.step == 1 || p.step == p.lastRead() {
			expected := p.task.before
			if p.step != 1 {
				expected = p.task.after
			}
			for _, line := range strings.Split(strings.ReplaceAll(expected, "\r\n", "\n"), "\n") {
				if !strings.Contains(text, line) {
					return nil, errors.New("missing file evidence")
				}
			}
		}
	}
	p.step++
	var item model.ResponseOutputItem
	switch {
	case p.step <= p.lastRead():
		args := map[string]any{"path": "sample.go"}
		name := "read_file"
		if p.step > 1 && p.step < p.lastRead() {
			name = "edit_file"
			args["edits"] = p.task.edits
			if p.task.retry && p.step == 2 {
				args["edits"] = []edit{{"1", "2"}}
			}
			if len(p.task.edits) == 0 {
				name = "write_file"
				delete(args, "edits")
				args["content"] = p.task.after
			}
		}
		raw, _ := json.Marshal(args)
		item = model.OutputFunctionCall{CallID: fmt.Sprint(p.step), Name: name, Arguments: string(raw)}
	case p.step == p.lastRead()+1:
		item = model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: "verified"}}}
	default:
		return nil, errors.New("unexpected request")
	}
	return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{item}}, nil
}

func (p *replayProvider) lastRead() int {
	if p.task.retry {
		return 4
	}
	return 3
}

func runOffline(output string, repeat int, projects []benchmarkCase) error {
	profile := model.ModelProfile{Provider: "offline", Model: "script"}
	project := core.DefaultProjectConfig()
	project.Models.Providers = map[string]model.ProviderConfig{"offline": {Protocol: model.ProtocolResponses}}
	project.Models.Profiles = map[string]model.ModelProfile{"offline": profile}
	project.Models.DefaultProfile = "offline"
	data, err := json.Marshal(project)
	if err != nil {
		return err
	}
	report := benchmarkReport{Version: reportVersion, Suite: "files", Strategy: "baseline", Repeats: repeat, Contract: fingerprint([]any{string(defaultCases), len(editTasks())}), TimeoutSeconds: int64(caseTimeout / time.Second), Profile: "offline", Model: "script", Protocol: "replay", Provider: "offline", CreatedAt: time.Now().UTC()}
	if len(projects) > 0 {
		report.Suite = "projects"
		report.Contract = fingerprint(projects)
	}
	for n := 1; n <= repeat; n++ {
		if len(projects) > 0 {
			for _, task := range projects {
				provider := projectReplay(task)
				r, err := runCase(data, profile, "offline", "replay", task, nil, map[string]model.Provider{provider.Name(): provider})
				if err != nil {
					return fmt.Errorf("replay %s: %w", task.ID, err)
				}
				r.Repeat = n
				report.Cases = append(report.Cases, r)
			}
			continue
		}
		for _, task := range editTasks() {
			test := task.benchmarkCase()
			test.ResponseMustContain = []string{"verified"}
			provider := &replayProvider{task: task}
			result, err := runCase(data, profile, "offline", "replay", test, nil, map[string]model.Provider{provider.Name(): provider})
			if err != nil {
				return err
			}
			result.Repeat = n
			failures, retries := 0, 0
			if task.reject || task.retry {
				failures = 1
			}
			if task.retry {
				retries = 1
			}
			result.Checks = append(result.Checks, checkResult{Description: "exact replay length and failures", Passed: provider.step == provider.lastRead()+1 && result.RequestCount == provider.step && result.ToolCalls == provider.lastRead() && result.ToolFailures == failures && result.ToolRetries == retries})
			report.Cases = append(report.Cases, result)
		}
	}
	return writeReport(output, report)
}
