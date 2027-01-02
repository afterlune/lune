package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func TestReplayContextMeasuresReuseWithoutDisclosingContents(t *testing.T) {
	var m replayMeter
	read := model.InputFunctionCallOutput{CallID: "private-id", Output: model.NewToolOutputText("private evidence")}
	again := read
	again.CallID = "different"
	tool := model.FunctionTool{Name: "private-tool", Parameters: json.RawMessage(`{"type":"object"}`)}
	add := model.InputAdditionalTools{Role: model.RoleDeveloper, Tools: []model.ResponseTool{tool}}
	req := model.ModelRequest{Model: "offline", Instructions: "private instructions", Tools: []model.ResponseTool{tool}, Input: model.NewResponseInputItems(add, read, again)}
	observe := func(turn int, mode string, summary bool) replayContext {
		ctx := modelruntime.WithRequestTrace(t.Context(), modelruntime.RequestTrace{Mode: mode})
		if summary {
			ctx = modelruntime.WithUsagePurpose(ctx, modelruntime.UsagePurposeCompaction)
		}
		if err := m.observe(ctx, turn, req); err != nil {
			t.Fatal(err)
		}
		return m.rows[len(m.rows)-1]
	}
	first := observe(1, "workspace", false)
	if first.Compared || first.Tools == 0 || first.Instructions == 0 || first.Additions == 0 || first.Results == 0 || first.DuplicateResults*2 != first.Results || first.Input < first.Results+first.Additions {
		t.Fatal(first)
	}
	if summary := observe(1, "workspace", true); summary.Compared || !summary.Summary {
		t.Fatal(summary)
	}
	if other := observe(1, "readonly", false); other.Compared {
		t.Fatal("compared across permissions")
	}
	next := observe(2, "workspace", false)
	if !next.Compared || next.Candidate == 0 || next.Candidate != next.Common || next.Turn != 2 {
		t.Fatal(next)
	}
	req.Tools = nil
	changed := observe(2, "workspace", false)
	if changed.Common == 0 || changed.Candidate != 0 || !reflect.DeepEqual(changed.Changed, []string{"tools"}) {
		t.Fatal(changed)
	}
	if raw, err := json.Marshal(m.rows); err != nil || strings.Contains(string(raw), "private") {
		t.Fatal("unsafe report")
	}
}

func TestPrunePreservesFailuresAndNonReadEvidence(t *testing.T) {
	for _, tc := range []struct{ name, kind string }{
		{"read_file", model.OutcomeFailure}, {"read_file", model.OutcomeUnknown},
		{"read_file", model.OutcomeCancelled}, {"read_file", model.OutcomeSkipped},
		{"command", model.OutcomeSuccess}, {"write_file", model.OutcomeSuccess},
	} {
		t.Run(tc.name+"-"+tc.kind, func(t *testing.T) {
			msg := model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("keep the decision")}
			call := model.InputFunctionCall{CallID: "reused", Name: tc.name, Arguments: `{"path":"note.txt"}`}
			out := model.InputFunctionCallOutput{CallID: call.CallID, Outcome: model.ToolOutcome{Kind: tc.kind}, Output: model.NewToolOutputText(strings.Repeat("evidence\n", 2400))}
			read := model.InputFunctionCall{CallID: call.CallID, Name: "read_file", Arguments: `{"path":"other.txt"}`}
			large := model.InputFunctionCallOutput{CallID: call.CallID, Outcome: model.ToolOutcome{Kind: model.OutcomeSuccess}, Output: model.NewToolOutputText(strings.Repeat("audit\n", 10500))}
			req := model.ModelRequest{Input: model.NewResponseInputItems(msg, call, out, msg, read, large, msg)}
			plan, err := contextengine.PlanLocal(req, 32000, 0)
			if err != nil {
				t.Fatal(err)
			}
			compactor := trialCompactor{sources: map[string]string{"note.txt": *out.Output.Text, "other.txt": *large.Output.Text}}
			items, _ := compactor.pruneOldText(req, plan)
			if len(items) != 7 || !reflect.DeepEqual(items[2], out) || reflect.DeepEqual(items[5], large) {
				t.Fatal("lost protected evidence or failed to prune the later read")
			}
		})
	}
}

func TestJournalReconcilesCoverageAndUnknownCosts(t *testing.T) {
	s := cacheSample(1, 80, 12)
	r := &s.Requests[0]
	r.ExecutionID, r.RequestID, r.Usage.TotalTokens = "e", "r", 80
	s.Totals = core.UsageTotals{}
	s.Totals.AddRequest(*r)
	turns := map[string]int{"e": 1}
	for _, field := range []*int64{&s.Totals.CacheInput, &s.Totals.CacheCreation, &s.Totals.CacheWrite, &s.Totals.EstimatedInput} {
		c := caseReport{Provider: "host", Model: "actual"}
		*field++
		if c.observeJournal(s, turns) == nil {
			t.Error("accepted inconsistent usage counters")
		}
		*field--
	}
	r.Available, r.Failed, r.Usage = false, true, core.Usage{}
	s.Totals = core.UsageTotals{}
	s.Totals.AddRequest(*r)
	c := caseReport{Provider: "host", Model: "actual"}
	if err := c.observeJournal(s, turns); err != nil || c.Measured || c.CacheMeasured || c.Usage.Unconfirmed != 1 {
		t.Fatal("unconfirmed attempt was lost", err)
	}
	s.Totals.Unconfirmed = 0
	if c.observeJournal(s, turns) == nil {
		t.Fatal("accepted missing failure cost")
	}
}
