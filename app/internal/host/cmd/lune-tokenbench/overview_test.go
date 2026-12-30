package main

import (
	"bytes"
	"encoding/json"
	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/internal/host/storage"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func TestReplayUsesActualRequests(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "workspace.db")
	db, err := session.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sample := cacheSample(1, 100, 80)
	r := sample.Requests[0]
	r.ExecutionID = "private-task"
	r.Provider = "chatgpt:private-account"
	r.RequestID = "private-request"
	raw, _ := json.Marshal(map[string]any{"history": []any{map[string]string{"type": "message", "role": "user", "content": "private-question"}}, "settings": map[string]string{"model_profile": "wrong"}, "session_usage": sample.Totals})
	if err := db.Create(ctx, session.Snapshot{ID: "private-id", Workspace: "fixture", Data: raw}); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(r)
	if err := db.CommitUsage(ctx, "private-id", "fixture", storage.UsageWrite{Key: storage.UsageKey{RequestID: r.RequestID}, Build: func(old json.RawMessage, _ bool) (storage.UsageChange, error) {
		return storage.UsageChange{Record: payload, Projection: old, Event: json.RawMessage("{}")}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := replayCLI([]string{"--db", path, "--session", "private-i", "--turn", "1"}, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "private") || strings.Contains(out.String(), "wrong") {
		t.Fatal("local data in report")
	}
	var report benchmarkReport
	if json.Unmarshal(out.Bytes(), &report) != nil || len(report.Rows) != 1 {
		t.Fatal("bad replay")
	}
	row := report.Rows[0]
	if row.Model != "actual" || row.Miss == nil || *row.Miss != 20 || row.TTFTMedianMs != nil || row.ReuseEstimate != nil || row.Tools != nil {
		t.Fatal("invalid counters")
	}
	if err := compareReplays(report, report, io.Discard); err != nil {
		t.Fatal(err)
	}
}
func TestOverviewRejectsIncompleteOrMixedReports(t *testing.T) {
	if runCLI([]string{"run", "--suite", "overview", "--live", "--repeat", "2"}) == nil {
		t.Fatal("short live run")
	}
	a := benchmarkReport{Suite: "long", Scenario: "overview", Strategy: "baseline", Repeats: 1, Model: "one", Cases: []caseReport{{ID: "overview", Runner: "a", Model: "one", Status: "failed", Turns: 1, Diagnostics: []turnEvidence{{Turn: 1, Status: "failed"}}, Contract: fingerprint(overviewScenario()), Repeat: 1}}}
	b := a
	b.Cases = append([]caseReport(nil), a.Cases...)
	b.Model = "two"
	b.Cases[0].Model = "two"
	if err := compareOverview(a, b, io.Discard); err != nil {
		t.Fatal(err)
	}
	b.Cases[0].Runner = "b"
	if compareOverview(a, b, io.Discard) == nil {
		t.Fatal("mixed builds")
	}
	b.Cases = nil
	if compareOverview(a, b, io.Discard) == nil {
		t.Fatal("missing trial")
	}
}
