package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/afterlune/lune/app/internal/filelock"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
)

func TestBenchmarkJournalDoesNotRollAt200(t *testing.T) {
	s := cacheSample(230, 100, 40)
	var c caseReport
	c.Model, c.Provider = "actual", "host"
	for i := range s.Requests {
		r := &s.Requests[i]
		r.ExecutionID = "a"
		if i >= 100 {
			r.ExecutionID = "b"
		}
		r.RequestID = fmt.Sprint(i%100, "-", i/100)
		r.Usage.TotalTokens = 110
		r.Usage.OutputTokens = 10
	}
	s.Totals.Total = 230 * 110
	s.Totals.Output = 230 * 10
	s.Requests[130].Purpose = core.UsagePurposeCompaction
	s.Requests[131].RequestChanges = []string{"after_compaction"}
	s.Requests[138].Failed = true
	s.Requests[139].RequestID = s.Requests[138].RequestID
	s.Requests[139].RequestAttempt = 2
	turns := map[string]int{"a": 1, "b": 2}
	for range 2 {
		if err := c.observeJournal(s, turns); err != nil {
			t.Fatal(err)
		}
		if !c.CacheMeasured || c.RequestCount != 230 || c.Usage.Total != 230*110 || c.PurposeUsage["main"].Requests != 229 || len(c.Attempts) != 230 || c.Attempts[131].Phase != "after-compaction" {
			t.Fatal("journal was truncated or double counted")
		}
	}
	s.Requests[139].RequestAttempt = 1
	if err := c.observeJournal(s, turns); err == nil {
		t.Fatal("accepted duplicate attempt")
	}
}

func TestLongReportRestart(t *testing.T) {
	r := benchmarkReport{Version: reportVersion, Suite: "long", Strategy: "baseline", Repeats: 1, Contract: "fixture"}
	s := longSuite{report: r}
	path := filepath.Join(t.TempDir(), "report.json")
	task := longScenarios()[0]
	r.Cases = []caseReport{{ID: task.ID, Repeat: 1, Contract: fingerprint(task), Status: "interrupted"}}
	if err := saveReport(path, r); err != nil {
		t.Fatal(err)
	}
	if s.prepareReport(path, false) == nil {
		t.Fatal("overwrote a report without asking for resume")
	}
	if err := s.prepareReport(path, true); err != nil {
		t.Fatal(err)
	}
	if err := s.runNext(t.Context(), path, task, 1); err != nil || len(s.report.Cases) != 1 || s.report.Cases[0].Status != "interrupted" {
		t.Fatal("replayed a potentially billed sample")
	}
	for _, modify := range []func(*benchmarkReport){
		func(r *benchmarkReport) { r.Contract = "changed" }, func(r *benchmarkReport) { r.Live = true }, func(r *benchmarkReport) { r.Strategy = "other" },
		func(r *benchmarkReport) { r.Reasoning = "high" }, func(r *benchmarkReport) { r.TokenBudget++ },
	} {
		other := longSuite{report: r}
		modify(&other.report)
		if err := other.prepareReport(path, true); err == nil {
			t.Fatal("mixed benchmark identities")
		}
	}
}

func TestLongLiveAdapterWithLocalServer(t *testing.T) {
	helper := os.Getenv("LUNE_TEST_SANDBOX")
	if helper == "" {
		t.Skip("requires a locally built Linux sandbox helper")
	}
	sc := longScenarios()[0]
	script := &scenarioReplay{scenario: sc}
	script.begin(0)
	var mu sync.Mutex
	var requests int
	canary := rand.Text()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var req model.ModelRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		ids := map[string]bool{}
		for _, item := range req.Input.Items {
			if c, ok := item.(model.InputFunctionCall); ok {
				if ids[c.CallID] {
					t.Error("duplicate ID in serialized replay")
				}
				ids[c.CallID] = true
			}
		}
		body, _ := json.Marshal(req)
		if strings.Contains(string(body), canary) || strings.Contains(string(body), "@transform") {
			t.Error("host settings or hidden verifier sent to model")
		}
		if req.MaxOutputTokens == nil || *req.MaxOutputTokens > caseBudget-int64(110*requests) {
			t.Error("scenario spending limit was reset")
		}
		requests++
		response, err := script.CreateResponse(r.Context(), req, model.ModelProfile{})
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if _, done := response.Output[0].(model.OutputMessage); done && script.turn+1 < len(sc.Turns) {
			script.begin(script.turn + 1)
		}
		response.Usage = model.ResponseUsage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110, InputTokensDetails: model.TokenInputDetails{CacheReported: true}}
		encoded, _ := json.Marshal(response)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":%s}\n\n", encoded)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "config.json")
	raw := fmt.Sprintf(`{"models":{"providers":{"test":{"baseURL":%q,"protocol":"responses","apiKey":%q}},"profiles":{"p":{"provider":"test","model":"demo","contextWindow":1000000}},"defaultProfile":"p"},"runtime":{},"extensions":{"unknown":%q},"ui":%q}`, server.URL, canary, canary, canary)
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := newLongSuite(t.Context(), true, path, "p", helper, 1)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.run(t.Context(), sc, 1)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !got.Measured || !got.CacheMeasured || failedCheck(got.Checks) || got.Status != "completed" || got.Usage.Total != int64(110*requests) || got.Turns != 3 || got.CommandsOK != 3 || !got.Attempts[1].Prefix.Compared {
		t.Fatalf("status=%s err=%s turns=%d requests=%d measured=%v cache=%v commands=%d", got.Status, got.ErrorType, got.Turns, requests, got.Measured, got.CacheMeasured, got.CommandsOK)
	}
	report, _ := json.Marshal(got)
	if strings.Contains(string(report), canary) || strings.Contains(string(report), "rules.go") {
		t.Fatal("private sample content leaked")
	}
}

func TestLongReportExclusiveOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "set.json")
	lock, err := filelock.AcquireFileLock(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := (longSuite{}).execute(t.Context(), path, true); !errors.Is(err, filelock.ErrFileLockInUse) {
		t.Fatal("concurrent report execution", err)
	}
}

func TestLongCLIRequiresExplicitScope(t *testing.T) {
	for _, args := range [][]string{
		{"run", "--suite", "long", "--live"},
		{"run", "--suite", "long", "--profile", "p"},
		{"run", "--suite", "long", "--config", "unused"},
		{"run", "--suite", "long", "--cases", "project", "--live", "--config", "unused"},
		{"run", "--suite", "other"},
		{"run", "--resume"},
	} {
		if err := runCLI(args); err == nil {
			t.Fatal(args)
		}
	}
}
