package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/cachewire"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// The test executable can stand in for the native helper under WSL. No
// account store is opened, even when the caller has an active subscription.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "chatgpt-stdio" {
		provider := &loginReplay{scenarioReplay: scenarioReplay{turn: -1}}
		info := loginInfo{Binding: "test-only", Model: "fixture", Window: 272000}
		if serveLoginProvider(os.Stdin, os.Stdout, info, provider, model.ModelProfile{Model: info.Model}) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type loginReplay struct{ scenarioReplay }

func (p *loginReplay) StreamResponse(ctx context.Context, req model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	if req.Instructions == "max_output_tokens" || req.Instructions == "sensitive" {
		partial := &model.ModelResponse{ID: "sensitive", Status: "incomplete", IncompleteDetails: &model.IncompleteDetails{Reason: req.Instructions}, Usage: model.ResponseUsage{InputTokens: 90, OutputTokens: 10, TotalTokens: 100}}
		if emit != nil {
			if err := emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: partial, Delta: "sensitive"}); err != nil {
				return nil, err
			}
		}
		return partial, &model.RequestError{Category: model.ErrorProtocol, Code: "chatgpt_response_incomplete"}
	}
	if req.Instructions == "reject" {
		rejected := &model.ModelResponse{Status: "failed", ID: "sensitive", Error: &model.ResponseError{Message: "sensitive"}, PromptCacheTurnState: "sensitive", ProviderContext: &model.ProviderContext{Protocol: "sensitive", Payload: json.RawMessage("null")}, Usage: model.ResponseUsage{InputTokens: 100, TotalTokens: 100}}
		if emit != nil {
			if err := emit(model.ModelStreamEvent{Type: model.ModelStreamFailed, Error: rejected.Error, Response: rejected, Delta: "sensitive"}); err != nil {
				return nil, err
			}
		}
		return rejected, &model.RequestError{Category: model.ErrorAuthentication, StatusCode: 401, Code: "sensitive", Cause: errors.New("sensitive")}
	}
	if req.Instructions == "disconnect" {
		os.Exit(1)
	}
	if req.Instructions == "stream" {
		if req.PromptCache == nil || req.PromptCache.ThreadID != "fixture" || emit == nil {
			return nil, errors.New("missing transport hints")
		}
		if err := emit(model.ModelStreamEvent{Type: model.ModelStreamTextDelta, Delta: "text", Raw: json.RawMessage("null"), Error: &model.ResponseError{Message: "sensitive"}}); err != nil {
			return nil, err
		}
		return &model.ModelResponse{Status: "completed", PromptCacheTurnState: "turn", ProviderContext: &model.ProviderContext{Protocol: "fixture", Payload: json.RawMessage("null")}}, nil
	}
	raw, _ := json.Marshal(req.Input)
	cachewire.ObserveRequestHeaders(ctx, nil, map[string]json.RawMessage{"input": raw})
	if modelruntime.UsagePurposeFromContext(ctx) != modelruntime.UsagePurposeCompaction {
		for _, task := range longScenarios() {
			if p.scenario.ID != "" && p.scenario.ID != task.ID {
				continue
			}
			for i, step := range task.Turns {
				if i > p.turn && bytes.Contains(raw, []byte(step.Task)) {
					p.scenario = task
					p.begin(i)
				}
			}
		}
		if p.turn < 0 {
			return nil, errors.New("missing instruction")
		}
	}
	if req.Instructions != "" {
		return nil, errors.New("unexpected benchmark system instructions")
	}
	reply, err := p.CreateResponse(ctx, req, profile)
	if err == nil {
		reply.Usage = model.ResponseUsage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110, InputTokensDetails: model.TokenInputDetails{CacheReported: true}}
	}
	return reply, err
}

func TestLoginProviderFraming(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"stream", "reject", "disconnect", "max_output_tokens", "sensitive"} {
		t.Run(mode, func(t *testing.T) {
			p, err := startLogin(t.Context(), exe)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := p.close(); err != nil {
					t.Error(err)
				}
			}()
			limit := int64(200)
			in := "test"
			req := model.ModelRequest{Model: "fixture", MaxOutputTokens: &limit, Input: &model.ResponseInput{Text: &in}, Instructions: mode, PromptCache: &model.PromptCacheHint{ThreadID: "fixture"}}
			if _, err := p.CreateResponse(t.Context(), req, model.ModelProfile{Model: "other"}); err == nil {
				t.Fatal("accepted wrong profile")
			}
			var events int
			m := model.ModelProfile{Model: "fixture"}
			result, err := p.StreamResponse(t.Context(), req, m, func(e model.ModelStreamEvent) error {
				events++
				if mode != "stream" {
					if e.Type != model.ModelStreamFailed || e.Error != nil || e.Response != nil || e.Delta != "" {
						t.Error("forwarded provider failure payload")
					}
					return nil
				}
				if e.Delta != "text" || e.Error != nil || len(e.Raw) != 0 {
					t.Error("stream event changed or leaked raw data")
				}
				return nil
			})
			if mode == "stream" {
				if err != nil || events != 1 || result == nil || result.PromptCacheTurnState != "turn" || result.ProviderContext == nil || result.ProviderContext.Protocol != "fixture" {
					t.Fatal("incomplete transport", err)
				}
				return
			}
			if err == nil || strings.Contains(err.Error(), "sensitive") {
				t.Fatal("missing or unsanitized failure")
			}
			if mode == "reject" && (events != 1 || result == nil || result.Error != nil || result.ProviderContext != nil || result.ID != "" || result.PromptCacheTurnState != "" || result.Usage.TotalTokens != 100) {
				t.Fatal("rejection lost usage or forwarded provider data")
			}
			var failure *model.RequestError
			if mode == "reject" && (!errors.As(err, &failure) || failure.Category != model.ErrorAuthentication || failure.StatusCode != 401 || failure.Code != "") {
				t.Fatal("lost failure category")
			}
			if mode == "max_output_tokens" || mode == "sensitive" {
				trace := &trialTrace{live: true}
				_, _ = trace.observeResponse(result, err)
				want := "incomplete_response"
				if mode == "max_output_tokens" {
					want = mode
				}
				raw, _ := json.Marshal(result)
				if events != 1 || result == nil || result.Usage.TotalTokens != 100 || result.Complete() || bytes.Contains(raw, []byte("sensitive")) ||
					trace.blocked == nil || trace.blocked.Category != model.ErrorProtocol || trace.blocked.Code != want {
					t.Fatal("incomplete response lost usage, exposed metadata or got the wrong classification")
				}
			}
			if _, err := p.CreateResponse(t.Context(), req, m); err == nil || !p.broken {
				t.Fatal("reused a failed exchange")
			}
		})
	}
}

func TestLoginRejectsUnboundedRequests(t *testing.T) {
	info := loginInfo{Model: "fixture", Binding: "fake"}
	text := rand.Text()
	for _, limit := range []int64{-1, 0, caseBudget + 1} {
		wire := loginRequest{Request: model.ModelRequest{Model: "fixture", Input: &model.ResponseInput{Text: &text}, MaxOutputTokens: &limit}, Timeout: time.Second}
		b, _ := json.Marshal(wire)
		var out bytes.Buffer
		err := serveLoginProvider(bytes.NewReader(b), &out, info, nil, model.ModelProfile{Model: info.Model})
		if err == nil || strings.Contains(err.Error()+out.String(), text) {
			t.Fatal("unsafe request accepted or echoed")
		}
	}
}

func TestOAuthSuiteAdmission(t *testing.T) {
	helper := os.Getenv("LUNE_TEST_SANDBOX")
	if helper == "" {
		t.Skip("requires a locally built Linux sandbox helper")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	opts := longOptions{live: true, paired: true, repeat: repetitionsForDecision, helper: helper, oauthHelper: exe}
	s, err := newLongSuite(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if s.login.Binding != "test-only" || s.report.Scenario != "" || s.report.Model != "fixture" {
		t.Fatal("wrong suite identity")
	}
	base := filepath.Join(t.TempDir(), "suite.json")
	s.login.Binding = "different"
	if err := s.execute(t.Context(), base, false); err == nil {
		t.Fatal("sent a task after the login changed")
	}
	if init, err := readReport(base); err != nil || len(init.Cases) != 0 {
		t.Fatal("login failure consumed a model attempt")
	}
	s.login.Binding = "test-only"
	if err := s.runNext(t.Context(), base, longScenarios()[0], 1); err != nil {
		t.Fatal(err)
	}
	r, err := readReport(base)
	if err != nil || len(r.Cases) != 1 || !r.Cases[0].passed() || len(r.Cases[0].Diagnostics) != 3 || !r.Cases[0].Measured {
		t.Fatal("missing full-suite diagnostic evidence", err)
	}
}

func TestSelectedPairThroughNativeHelper(t *testing.T) {
	helper := os.Getenv("LUNE_TEST_SANDBOX")
	if helper == "" {
		t.Skip("requires a locally built Linux sandbox helper")
	}
	exe := os.Getenv("LUNE_TEST_OAUTH_HELPER")
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			t.Fatal(err)
		}
	}
	s, err := newLongSuite(t.Context(), longOptions{live: true, paired: true, repeat: 1, helper: helper, oauthHelper: exe, scenario: "rate-revision", pruneFirst: true})
	if err != nil {
		t.Fatal(err)
	}
	if s.login.Binding != "test-only" || s.login.Model != "fixture" {
		t.Fatal("requires the test executable")
	}
	dir := t.TempDir()
	base, candidate := filepath.Join(dir, "pair.json"), filepath.Join(dir, "pair.candidate.json")
	if err := s.execute(t.Context(), base, false); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := compareReports(base, candidate, &out); err != nil || !strings.Contains(out.String(), "Diagnostic only") || strings.Count(out.String(), "hidden=passed") != 6 {
		t.Fatal("missing diagnostic comparison", err)
	}
	a, err := readReport(base)
	if err != nil {
		t.Fatal(err)
	}
	b, err := readReport(candidate)
	if err != nil {
		t.Fatal(err)
	}
	if compareLong(a, b, io.Discard) == nil {
		t.Fatal("selected pair qualified for promotion")
	}
	for _, report := range []benchmarkReport{a, b} {
		c := report.Cases[0]
		if !c.passed() || !c.Measured || !c.CacheMeasured || c.Usage.Total != int64(c.RequestCount*110) || len(c.Diagnostics) != 3 || !c.Diagnostics[1].Reopened || !c.Restarted {
			t.Fatal("incomplete trial")
		}
		for _, d := range c.Diagnostics {
			if d.Main == 0 || d.WithInstruction != d.Main || !d.Verified || d.Commands != 1 || d.ToolFailures != 0 || d.LastExit == nil || *d.LastExit != 0 {
				t.Fatalf("missing turn evidence: %+v", d)
			}
		}
		raw, _ := json.Marshal(report)
		for _, private := range []string{"test-only", "rules.go", revisedFee, "go test", "audit-2.log", "@transform"} {
			if bytes.Contains(raw, []byte(private)) {
				t.Fatal("private report data")
			}
		}
	}
	if !b.Cases[0].Diagnostics[0].EvidenceReturned || b.Cases[0].Diagnostics[0].AuditReads != 1 || a.Cases[0].Diagnostics[0].AuditReads != 0 {
		t.Fatal("missing tool evidence")
	}
	if err := s.execute(t.Context(), base, true); err != nil {
		t.Fatal(err)
	}
	for i, path := range []string{base, candidate} {
		again, err := readReport(path)
		if err != nil || fingerprint(again) != fingerprint([]benchmarkReport{a, b}[i]) {
			t.Fatal("resumed a completed trial")
		}
	}
	b.Cases[0].Status = "interrupted"
	if err := saveReport(candidate, b); err != nil {
		t.Fatal(err)
	}
	if err := s.execute(t.Context(), base, true); err == nil {
		t.Fatal("resumed an interrupted live attempt")
	}
}

func TestSelectedTrialStopsAtFirstUnmeasuredRequest(t *testing.T) {
	for _, u := range []model.ResponseUsage{
		{}, {OutputTokens: 1, TotalTokens: 1}, {InputTokens: 100, OutputTokens: 7, TotalTokens: 100}, {InputTokens: caseBudget, TotalTokens: caseBudget + 1},
	} {
		trace := &trialTrace{live: true}
		if _, err := trace.observeResponse(&model.ModelResponse{Usage: u}, nil); err == nil {
			t.Fatal("accepted uncertain usage")
		}
		// A nil embedded provider panics if a second request gets through.
		p := traceProvider{trace: trace}
		if _, err := p.CreateResponse(t.Context(), model.ModelRequest{}, model.ModelProfile{}); err == nil {
			t.Fatal("admitted another request")
		}
		if _, err := p.StreamResponse(t.Context(), model.ModelRequest{}, model.ModelProfile{}, nil); err == nil {
			t.Fatal("admitted another stream")
		}
	}
	trace := &trialTrace{live: true}
	if _, err := trace.observeResponse(&model.ModelResponse{Usage: model.ResponseUsage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12}}, nil); err != nil {
		t.Fatal("missing cache counts should not hide measured usage")
	}
	if total, uncached := turnCosts([]attemptReport{{Turn: 1, Measured: true, Usage: core.Usage{TotalTokens: 12}}}, 1); total != "12" || uncached != "unknown" {
		t.Fatal("missing cache count reported as zero")
	}
}
