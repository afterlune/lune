package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

type benchHTTPProvider struct {
	name    string
	baseURL string
}

func (p benchHTTPProvider) Name() string { return p.name }

func (p benchHTTPProvider) CreateResponse(ctx context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.baseURL, "/")+"/responses", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		if data, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
			var env struct {
				Response *publicmodel.ModelResponse `json:"response"`
			}
			if json.Unmarshal([]byte(data), &env) == nil && env.Response != nil {
				return env.Response, nil
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return nil, io.EOF
}

func (p benchHTTPProvider) StreamResponse(ctx context.Context, req publicmodel.ModelRequest, prof publicmodel.ModelProfile, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	req.Stream = true
	reply, err := p.CreateResponse(ctx, req, prof)
	if err == nil && emit != nil {
		err = emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: reply})
	}
	return reply, err
}

func TestRunBenchmarkUsesMeasuredCoreUsageWithoutExternalProvider(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var request publicmodel.ModelRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		response := &publicmodel.ModelResponse{Status: "completed", Output: []publicmodel.ResponseOutputItem{publicmodel.OutputMessage{
			Role: publicmodel.RoleAssistant, Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: "4"}},
		}}}
		response.Usage = publicmodel.ResponseUsage{
			InputTokens: 100, OutputTokens: 2, TotalTokens: 102,
			InputTokensDetails: publicmodel.TokenInputDetails{CachedTokens: 40, CacheCreationTokens: 10, CacheWriteTokens: 5},
		}
		if !request.Stream {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(response); err != nil {
				t.Errorf("encode response: %v", err)
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		data, err := json.Marshal(struct {
			Type     string                     `json:"type"`
			Response *publicmodel.ModelResponse `json:"response"`
		}{Type: "response.completed", Response: response})
		if err != nil {
			t.Errorf("encode response: %v", err)
			return
		}
		_, _ = fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", data)
	}))
	defer server.Close()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	config := fmt.Sprintf(`{"models":{"providers":{"host":{"protocol":"responses","baseURL":%q,"apiKey":"test"}},"profiles":{"primary":{"provider":"host","model":"test-model"}},"defaultProfile":"primary"},"runtime":{}}`, server.URL)
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	casesPath := filepath.Join(dir, "cases.json")
	if err := os.WriteFile(casesPath, []byte(`[{"id":"answer","input":"What is two plus two?","responseMustContain":["4"]}]`), 0600); err != nil {
		t.Fatal(err)
	}
	reportPath := filepath.Join(dir, "report.json")
	adapters := []publicmodel.ProtocolAdapter{{
		Protocol: "responses",
		NewProvider: func(name string, cfg publicmodel.ProviderConfig) (publicmodel.Provider, error) {
			return benchHTTPProvider{name: name, baseURL: cfg.BaseURL}, nil
		},
	}}
	if err := runBenchmarkWithAdapters(configPath, casesPath, "primary", reportPath, 1, adapters); err != nil {
		t.Fatalf("runBenchmark: %v", err)
	}
	data, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	var report benchmarkReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Cases) != 1 || report.Cases[0].Status != "completed" || !report.Cases[0].Measured || report.Cases[0].Usage.Total != 102 {
		t.Fatalf("benchmark report = %#v", report)
	}
	if report.Cases[0].RequestCount != 1 || requests != 1 || !report.Cases[0].Checks[0].Passed {
		t.Fatalf("request count=%d provider requests=%d checks=%#v", report.Cases[0].RequestCount, requests, report.Cases[0].Checks)
	}
	if usage := report.Cases[0].PurposeUsage["main"]; usage.Input != 100 || usage.Total != 102 || usage.Cached != 40 || usage.CacheCreation != 10 || usage.CacheWrite != 5 {
		t.Fatalf("purpose usage = %+v", report.Cases[0].PurposeUsage)
	}
	if !strings.Contains(report.Cases[0].FinalText, "4") {
		t.Fatalf("final response = %q", report.Cases[0].FinalText)
	}
}
