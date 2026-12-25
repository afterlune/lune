package main

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	modeladapters "github.com/afterlune/lune/app/adapters/model"
	core "github.com/afterlune/lune/app/internal/host"
	projectconfig "github.com/afterlune/lune/app/internal/host/internal/config"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/tools"
)

//go:embed testdata/cases.json
var defaultCases []byte

type benchmarkCase struct {
	ID                  string              `json:"id"`
	Input               string              `json:"input"`
	History             json.RawMessage     `json:"history,omitempty"`
	Files               map[string]string   `json:"files,omitempty"`
	ResponseMustContain []string            `json:"responseMustContain,omitempty"`
	FilesExact          map[string]string   `json:"filesExact,omitempty"`
	FilesMustContain    map[string][]string `json:"filesMustContain,omitempty"`
}

func runBenchmark(configPath, casesPath, profile, outputPath string, repeat int) error {
	return runBenchmarkWithAdapters(configPath, casesPath, profile, outputPath, repeat, nil)
}

func runBenchmarkWithAdapters(configPath, casesPath, profile, outputPath string, repeat int, adapters []publicmodel.ProtocolAdapter) error {
	project, err := projectconfig.Load(configPath)
	if err != nil {
		return err
	}
	modelConfig := project.ModelConfig()
	if profile == "" {
		profile = modelConfig.DefaultModel
	}
	if _, ok := modelConfig.Models[profile]; !ok {
		return fmt.Errorf("model profile %q is not configured", profile)
	}
	adapters, err = modeladapters.WithOverrides(adapters)
	if err != nil {
		return err
	}
	casesData := defaultCases
	if casesPath != "" {
		casesData, err = os.ReadFile(casesPath)
		if err != nil {
			return fmt.Errorf("read benchmark cases: %w", err)
		}
	}
	var cases []benchmarkCase
	if err := json.Unmarshal(casesData, &cases); err != nil {
		return fmt.Errorf("decode benchmark cases: %w", err)
	}
	if casesPath == "" {
		for _, task := range editTasks() {
			if !task.reject {
				cases = append(cases, task.benchmarkCase())
			}
		}
	}
	if len(cases) == 0 {
		return errors.New("benchmark case list is empty")
	}
	if err := validateCases(cases); err != nil {
		return err
	}
	configData, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	modelProfile := modelConfig.Models[profile]
	protocol := modelConfig.Providers[modelProfile.Provider].Protocol
	report := benchmarkReport{
		Version: 1, Profile: profile, Provider: modelProfile.Provider, Protocol: protocol, Model: modelProfile.Model,
		CreatedAt: time.Now().UTC(),
	}
	for run := 1; run <= repeat; run++ {
		for _, testCase := range cases {
			result, err := runCase(configData, modelProfile, profile, protocol, testCase, adapters, nil)
			if err != nil {
				return fmt.Errorf("case %s run %d: %w", testCase.ID, run, err)
			}
			result.Repeat = run
			report.Cases = append(report.Cases, result)
		}
	}
	return writeReport(outputPath, report)
}

func writeReport(outputPath string, report benchmarkReport) error {
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("encode benchmark report: %w", err)
	}
	if err := os.WriteFile(outputPath, append(encoded, '\n'), 0600); err != nil {
		return fmt.Errorf("write benchmark report: %w", err)
	}
	passed := 0
	for _, r := range report.Cases {
		if r.Status == "completed" && r.ErrorType == "" && !failedCheck(r.Checks) {
			passed++
		}
	}
	fmt.Printf("passed %d/%d runs\n", passed, len(report.Cases))
	if passed != len(report.Cases) {
		return errors.New("benchmark failed objective checks or execution")
	}
	return nil
}

func validateCases(cases []benchmarkCase) error {
	seen := make(map[string]struct{}, len(cases))
	for _, testCase := range cases {
		if strings.TrimSpace(testCase.ID) == "" || strings.TrimSpace(testCase.Input) == "" {
			return errors.New("every benchmark case needs an id and input")
		}
		if _, exists := seen[testCase.ID]; exists {
			return fmt.Errorf("duplicate benchmark case id %q", testCase.ID)
		}
		seen[testCase.ID] = struct{}{}
		if len(testCase.History) > 0 && !json.Valid(testCase.History) {
			return fmt.Errorf("case %q has invalid history JSON", testCase.ID)
		}
		for path := range testCase.Files {
			if _, err := safeRelativePath(path); err != nil {
				return fmt.Errorf("case %q file fixture: %w", testCase.ID, err)
			}
		}
		for path := range testCase.FilesExact {
			if _, err := safeRelativePath(path); err != nil {
				return fmt.Errorf("case %q exact file: %w", testCase.ID, err)
			}
		}
		for path := range testCase.FilesMustContain {
			if _, err := safeRelativePath(path); err != nil {
				return fmt.Errorf("case %q file check: %w", testCase.ID, err)
			}
		}
	}
	return nil
}

func runCase(configData []byte, profileConfig publicmodel.ModelProfile, profile, protocol string, testCase benchmarkCase, adapters []publicmodel.ProtocolAdapter, providers map[string]publicmodel.Provider) (caseReport, error) {
	workspace, err := os.MkdirTemp("", "lune-tokenbench-workspace-")
	if err != nil {
		return caseReport{}, err
	}
	defer os.RemoveAll(workspace)
	stateDir, err := os.MkdirTemp("", "lune-tokenbench-state-")
	if err != nil {
		return caseReport{}, err
	}
	defer os.RemoveAll(stateDir)
	var project core.ProjectConfig
	if err := json.Unmarshal(configData, &project); err != nil {
		return caseReport{}, fmt.Errorf("decode benchmark project config: %w", err)
	}
	for name, content := range testCase.Files {
		path, err := safeRelativePath(name)
		if err != nil {
			return caseReport{}, err
		}
		fullPath := filepath.Join(workspace, path)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0700); err != nil {
			return caseReport{}, err
		}
		if err := os.WriteFile(fullPath, []byte(content), 0600); err != nil {
			return caseReport{}, err
		}
	}
	// Synthetic cases may read and edit their temporary fixtures. Never
	// provide a command executor, web tools or the user's session store.
	set, err := tools.NewToolset(tools.ToolsetOptions{Workspace: workspace, StateDir: stateDir})
	if err != nil {
		return caseReport{}, err
	}
	defer set.Close(context.Background())
	var files []tool.Registration
	for _, reg := range set.Registrations() {
		switch reg.Metadata.PermissionClass {
		case tool.PermissionWorkspaceRead, tool.PermissionWorkspaceWrite:
			files = append(files, reg)
		}
	}
	// A retry is the next execution of the same tool on the same path
	// after a failure. Never include arguments or file contents in the report.
	var mu sync.Mutex
	var calls, failures, retries int
	failed := map[[2]string]bool{}
	count := func(ctx context.Context, inv tool.ToolInvocation, next tool.ToolInvoker) tool.Result {
		var args struct{ Path string }
		_ = json.Unmarshal(inv.Arguments, &args)
		key := [2]string{inv.Name, filepath.Clean(args.Path)}
		mu.Lock()
		calls++
		if failed[key] {
			retries++
			delete(failed, key)
		}
		mu.Unlock()
		result := next(ctx, inv)
		if result.Err != nil {
			mu.Lock()
			failures++
			failed[key] = true
			mu.Unlock()
		}
		return result
	}
	client, err := core.New(core.Config{ToolInterceptors: []tool.Interceptor{count}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), ModelProviders: providers, Workspace: workspace, StateDir: stateDir, ProtocolAdapters: adapters, ProjectConfig: &project,
		Tools: files, PermissionPolicy: set.PermissionPolicy(nil)})
	if err != nil {
		return caseReport{}, err
	}
	defer client.Close(context.Background())
	history := testCase.History
	if len(history) == 0 {
		history = json.RawMessage("null")
	}
	session, err := client.CreateSession(context.Background(), history)
	if err != nil {
		return caseReport{}, err
	}
	if err := client.SetSessionSettings(context.Background(), session.ID, core.SessionSettings{ModelProfile: profile, PermissionMode: string(core.PermissionWorkspace)}); err != nil {
		return caseReport{}, err
	}
	input, err := core.NewTaskInput(testCase.Input)
	if err != nil {
		return caseReport{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	started := time.Now()
	limit := int64(100_000)
	if protocol == "replay" {
		limit = 0
	}
	result, runErr := client.RunTask(ctx, core.TaskRequest{
		SessionID: session.ID, Input: input, NoInteractiveDecisions: true,
		Execution: core.ExecutionOptions{MaxSteps: 20, TokenBudget: limit, ModelMaxAttempts: 1},
	})
	duration := time.Since(started)
	saved, getErr := client.GetSession(context.Background(), session.ID)
	if getErr != nil {
		return caseReport{}, getErr
	}
	checks := evaluateCase(workspace, testCase, finalText(result.Response))
	if protocol == "replay" {
		page, err := client.TaskChanges(ctx, session.ID, result.ExecutionID, "", 0)
		if err != nil {
			return caseReport{}, err
		}
		before, after := testCase.Files["sample.go"], testCase.FilesExact["sample.go"]
		matches := before == after && len(page.Files) == 0
		if before != after && len(page.Files) == 1 {
			f := page.Files[0]
			matches = f.Path == "sample.go" && f.Kind == "modified" && f.BeforeHash == fmt.Sprintf("%x", sha256.Sum256([]byte(before))) && f.AfterHash == fmt.Sprintf("%x", sha256.Sum256([]byte(after)))
		}
		checks = append(checks, checkResult{Description: "task changes match original and final bytes", Passed: matches && !page.Unverified && page.Next == "" && page.ExecutionID == result.ExecutionID})
	}
	mu.Lock()
	caseResult := caseReport{
		ToolCalls: calls, ToolFailures: failures, ToolRetries: retries,
		ID: testCase.ID, Status: string(result.Status), DurationMillis: duration.Milliseconds(),
		Usage: saved.TaskUsage, Protocol: protocol, Checks: checks,
	}
	mu.Unlock()
	for _, request := range saved.UsageRequests {
		caseResult.PurposeUsage.add(string(request.Purpose), request.Usage, request.Available)
	}
	caseResult.Measured = saved.TaskUsage.Requests > 0 && saved.TaskUsage.Measured == saved.TaskUsage.Requests && len(saved.UsageRequests) == saved.TaskUsage.Requests
	caseResult.RequestCount = saved.TaskUsage.Requests
	caseResult.EstimatedInput = saved.TaskUsage.EstimatedInput
	caseResult.Provider = profileConfig.Provider
	caseResult.Model = profileConfig.Model
	if runErr != nil {
		caseResult.ErrorType = fmt.Sprintf("%T", runErr)
	}
	return caseResult, nil
}

func safeRelativePath(value string) (string, error) {
	if strings.TrimSpace(value) == "" || filepath.IsAbs(value) || filepath.VolumeName(value) != "" {
		return "", fmt.Errorf("path %q must be relative", value)
	}
	clean := filepath.Clean(value)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes the temporary workspace", value)
	}
	return clean, nil
}

func evaluateCase(workspace string, testCase benchmarkCase, response string) []checkResult {
	checks := make([]checkResult, 0, len(testCase.ResponseMustContain)+len(testCase.FilesMustContain))
	for i, expected := range testCase.ResponseMustContain {
		checks = append(checks, checkResult{Description: fmt.Sprintf("response check %d", i+1), Passed: strings.Contains(response, expected)})
	}
	names := make([]string, 0, len(testCase.FilesMustContain))
	for name := range testCase.FilesMustContain {
		names = append(names, name)
	}
	sort.Strings(names)
	for i, name := range names {
		expectedValues := testCase.FilesMustContain[name]
		path, err := safeRelativePath(name)
		if err != nil {
			checks = append(checks, checkResult{Description: fmt.Sprintf("file check %d", i+1), Passed: false})
			continue
		}
		content, err := os.ReadFile(filepath.Join(workspace, path))
		for j, expected := range expectedValues {
			checks = append(checks, checkResult{Description: fmt.Sprintf("file check %d.%d", i+1, j+1), Passed: err == nil && strings.Contains(string(content), expected)})
		}
	}
	if len(testCase.FilesExact) > 0 {
		// Exact cases describe the entire permitted delta. Preserve every other
		// fixture and reject unexpected files or symlinks in the temporary tree.
		expected := map[string]string{}
		for path, text := range testCase.Files {
			expected[filepath.Clean(path)] = text
		}
		for path, text := range testCase.FilesExact {
			expected[filepath.Clean(path)] = text
		}
		ok := true
		err := filepath.WalkDir(workspace, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(workspace, path)
			if err != nil {
				return err
			}
			want, exists := expected[rel]
			if !exists || !entry.Type().IsRegular() {
				ok = false
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if string(data) != want {
				ok = false
			}
			delete(expected, rel)
			return nil
		})
		checks = append(checks, checkResult{Description: "exact workspace contents", Passed: ok && err == nil && len(expected) == 0})
	}
	return checks
}

func finalText(raw json.RawMessage) string {
	var response publicmodel.Response
	if json.Unmarshal(raw, &response) != nil {
		return ""
	}
	var builder strings.Builder
	for _, item := range response.Output {
		message, ok := item.(publicmodel.OutputMessage)
		if !ok {
			continue
		}
		for _, part := range message.Content {
			if output, ok := part.(publicmodel.OutputText); ok {
				builder.WriteString(output.Text)
			}
		}
	}
	return builder.String()
}
