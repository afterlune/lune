package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// The model receives only the current instruction and its workspace.
// The external runner keeps the sequence, limits and contract identifier.
type fixture struct {
	ID           string            `json:"id"`
	Group        string            `json:"group"`
	Contract     string            `json:"contract"`
	Files        map[string]string `json:"files"`
	History      json.RawMessage   `json:"history,omitempty"`
	Turns        []string          `json:"turns"`
	RestartAfter int               `json:"restartAfter,omitempty"`
	Window       int64             `json:"contextWindow,omitempty"`
	Reserve      int64             `json:"reserveOutputTokens,omitempty"`
	Threshold    float64           `json:"compactThreshold,omitempty"`
}

func portableProjects() ([]benchmarkCase, error) {
	var projects []benchmarkCase
	if err := json.Unmarshal(projectCases, &projects); err != nil {
		return nil, err
	}
	return projects, validateCases(projects)
}

func exportFixtures(w io.Writer) error {
	projects, err := portableProjects()
	if err != nil {
		return err
	}
	var cases []fixture
	for _, p := range projects {
		group, _, _ := strings.Cut(p.ID, "-")
		cases = append(cases, fixture{ID: p.ID, Group: group, Contract: fingerprint(p), Files: p.Files, Turns: []string{p.Input}})
	}
	for _, sc := range longScenarios() {
		f := fixture{ID: sc.ID, Group: "long", Contract: fingerprint(sc), Files: sc.Files, History: sc.History}
		for _, stage := range sc.Turns {
			f.Turns = append(f.Turns, stage.Task)
		}
		if sc.Restart {
			f.RestartAfter = 1
		}
		if sc.pressure() {
			f.Window, f.Reserve, f.Threshold = pressureWindow, pressureReserve, pressureThreshold
		}
		cases = append(cases, f)
	}
	return json.NewEncoder(w).Encode(map[string]any{"cases": cases, "tokenBudget": caseBudget, "timeoutSeconds": int(caseTimeout.Seconds())})
}

// Only the independent checker sees the answer key. Staged submissions
// run inside the same isolated judge as a native long task.
func checkFixture(id, root string, turn int, helper string, in io.Reader, out io.Writer) error {
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return errors.New("expected a real workspace directory")
	}
	projects, err := portableProjects()
	if err != nil {
		return err
	}
	finish := func(checks []checkResult) error {
		if err := json.NewEncoder(out).Encode(checks); err != nil {
			return err
		}
		if len(checks) == 0 || failedCheck(checks) {
			return errors.New("submission failed objective checks")
		}
		return nil
	}
	for _, p := range projects {
		if p.ID != id {
			continue
		}
		if turn != 1 {
			return errors.New("file tasks have exactly one turn")
		}
		var answer []byte
		if p.ResponseExact != "" {
			answer, err = io.ReadAll(io.LimitReader(in, 4097))
			if err != nil || len(answer) > 4096 {
				return errors.New("expected a short text answer on stdin")
			}
		}
		return finish(evaluateCase(root, p, string(answer)))
	}
	for _, sc := range longScenarios() {
		if sc.ID != id {
			continue
		}
		if turn < 1 || turn > len(sc.Turns) {
			return errors.New("turn outside task")
		}
		ctx, cancel := context.WithTimeout(context.Background(), caseTimeout)
		defer cancel()
		lab, err := checkRuntime(ctx, helper)
		if err != nil {
			return err
		}
		checks, err := lab.verify(ctx, root, sc, turn-1)
		if err != nil {
			return err
		}
		return finish(checks)
	}
	return fmt.Errorf("unknown fixture %q", id)
}
