package main

import (
	"encoding/json"
	"strings"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func TestRecoveredEvidenceSurvivesAnotherHandoff(t *testing.T) {
	tasks, err := selectedScenarios("rate-revision")
	if err != nil {
		t.Fatal(err)
	}
	task := tasks[0]
	line := strings.Split(task.Files["audit-2.log"], "\n")[auditContractLine-1]
	read := model.InputFunctionCall{CallID: "same", Name: "read_file", Arguments: `{"path":"audit-2.log"}`}
	result := model.InputFunctionCallOutput{CallID: "same", Output: model.NewToolOutputText(numberedAudit(line) + "\n")}
	p := scenarioReplay{scenario: task}
	ctx := modelruntime.WithUsagePurpose(t.Context(), modelruntime.UsagePurposeCompaction)
	handoff := func(input *model.ResponseInput) *model.ResponseInput {
		t.Helper()
		response, err := p.CreateResponse(ctx, model.ModelRequest{Input: input}, model.ModelProfile{})
		if err != nil {
			t.Fatal(err)
		}
		return model.NewResponseInputItems(model.InputMessage{Role: model.RoleAssistant,
			Content: model.NewMessageText("Earlier conversation summary:\n" + modelruntime.ResponseText(response.Output))})
	}
	input := handoff(handoff(model.NewResponseInputItems(read, result)))
	p.begin(1)
	if err := p.requireEvidence(input.Items); err != nil || len(p.requiredLines) != 0 {
		t.Fatal("re-read a rule already recovered from the source", err)
	}
	wrong := read
	wrong.Arguments = `{"path":"audit-1.log"}`
	failed := result
	failed.Outcome.Kind = model.OutcomeFailure
	input = handoff(model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(line)},
		read, failed, wrong, result))
	p.begin(1)
	if err := p.requireEvidence(input.Items); err != nil || len(p.requiredLines) != 1 {
		t.Fatal("accepted quoted, failed or unrelated evidence", err)
	}
}

func TestReadEvidenceUsesCommittedResults(t *testing.T) {
	s := core.Session{}
	var items []model.InputItem
	var records []core.UsageRecord
	for i, tc := range []struct{ path, value, outcome string }{
		{"private-a", "first", model.OutcomeSuccess},
		{"private-a", "error", model.OutcomeFailure},
		{"private-a", "first", model.OutcomeSuccess},
		{"private-a", "second", model.OutcomeSuccess},
		{"private-b", "second", model.OutcomeSuccess},
		{"private-a", "second", model.OutcomeSuccess},
	} {
		exec := tc.path + string(rune('a'+i))
		records = append(records, core.UsageRecord{ExecutionID: exec, Request: i + 1, Model: "test"})
		s.Origins = append(s.Origins, storage.Origin{ExecutionID: exec, Start: len(items), Count: 1},
			storage.Origin{ExecutionID: exec, Start: len(items) + 1, Count: 1, Outcome: model.ToolOutcome{Kind: tc.outcome}})
		items = append(items, model.InputFunctionCall{CallID: "same", Name: "read_file", Arguments: `{"path":"` + tc.path + `"}`},
			model.InputFunctionCallOutput{CallID: "same", Output: model.NewToolOutputText(tc.value)})
	}
	s.SessionUsage.Requests = len(records)
	var err error
	s.History, err = json.Marshal(model.NewResponseInputItems(items...))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := replayRows(s, records)
	if err != nil || len(rows) != len(records) {
		t.Fatal("replay missing", err)
	}
	var trace trialTrace
	for i, r := range rows {
		d := &turnEvidence{Turn: i + 1}
		trace.begin(d, "")
		if err := trace.observeTranscript(s, records[i].ExecutionID); err != nil {
			t.Fatal(err)
		}
		if d.Reads != 1 || d.RepeatedReads != []int{0, 0, 1, 0, 0, 1}[i] || d.ChangedReads != []int{0, 0, 0, 1, 0, 0}[i] ||
			r.RepeatedReads == nil || *r.RepeatedReads != d.RepeatedReads || r.ChangedReads == nil || *r.ChangedReads != d.ChangedReads {
			t.Fatalf("turn %d: reads=%d repeated=%d changed=%d", i+1, d.Reads, d.RepeatedReads, d.ChangedReads)
		}
		data, err := json.Marshal([]any{d, r})
		if err != nil || strings.Contains(string(data), "private-") || strings.Contains(string(data), "second") {
			t.Fatal("report exposed read contents")
		}
	}
}
