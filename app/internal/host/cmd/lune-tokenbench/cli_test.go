package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
)

func TestTokenbenchCLIRegistersBuiltInProtocols(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Tools []struct{ Name string } }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		var names []string
		for _, tool := range body.Tools {
			names = append(names, tool.Name)
		}
		slices.Sort(names)
		if !slices.Equal(names, []string{"edit_file", "read_file", "write_file"}) {
			t.Errorf("unexpected benchmark tools: %v", names)
		}
		response := `{"id":"demo","status":"completed","model":"test-model","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"four"}]}],"usage":{"input_tokens":100,"output_tokens":1,"total_tokens":101}}`
		if requests.Add(1) == 1 {
			response = `{"id":"first","status":"completed","model":"test-model","output":[{"type":"function_call","call_id":"call_1","name":"write_file","arguments":"{\"path\":\"greeting.txt\",\"content\":\"hello\"}"}],"usage":{"input_tokens":50,"output_tokens":5,"total_tokens":55}}`
		}
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":%s}\n\n", response)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, response)
	}))
	defer server.Close()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	cases := filepath.Join(dir, "cases.json")
	config := fmt.Sprintf(`{"models":{"providers":{"mock":{"protocol":"responses","baseURL":%q}},"profiles":{"main":{"provider":"mock","model":"test-model"}},"defaultProfile":"main"},"runtime":{}}`, server.URL)
	if err := os.WriteFile(cfg, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cases, []byte(`[{"id":"demo","input":"write a greeting and answer two plus two","responseMustContain":["four"],"filesMustContain":{"greeting.txt":["hello"]}}]`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runCLI([]string{"run", "--live", "--config", cfg, "--cases", cases, "--out", filepath.Join(dir, "out.json")}); err != nil {
		t.Fatal(err)
	}
	report, err := readReport(filepath.Join(dir, "out.json"))
	if err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 || len(report.Cases) != 1 {
		t.Fatalf("requests=%d, cases=%+v", requests.Load(), report.Cases)
	}
	got := report.Cases[0]
	if got.Status != "completed" || !got.Measured || got.Usage.Total != 156 || got.RequestCount != 2 || len(got.Checks) != 2 || !got.Checks[0].Passed || !got.Checks[1].Passed {
		t.Fatalf("unexpected result: %+v", got)
	}
}

func TestOfflineTaskReplay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.json")
	if err := runCLI([]string{"run", "--config", filepath.Join(dir, "unread"), "--out", path}); err == nil {
		t.Fatal("allowed model config without live opt-in")
	}
	if err := runCLI([]string{"run", "--repeat", "2", "--out", path}); err != nil {
		t.Fatal(err)
	}
	report, err := readReport(path)
	if err != nil || len(report.Cases) != 2*len(editTasks()) || len(editTasks()) < 12 {
		t.Fatal(err)
	}
	for _, r := range report.Cases {
		if r.RequestCount != r.ToolCalls+1 || r.ToolCalls < 3 || r.Measured || failedCheck(r.Checks) || r.Status != "completed" {
			t.Fatal("invalid offline replay")
		}
	}
}

func TestExactWorkspaceChecks(t *testing.T) {
	dir := t.TempDir()
	task := benchmarkCase{Files: map[string]string{"keep": "before"}, FilesExact: map[string]string{"edit": "after\r\n"}}
	put := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	verify := func(want bool) {
		t.Helper()
		checks := evaluateCase(dir, task, "")
		if len(checks) != 1 || checks[0].Passed != want {
			t.Fatalf("checks %+v, want %v", checks, want)
		}
	}
	put("keep", "before")
	verify(false)
	put("edit", "after\n")
	verify(false)
	put("edit", "after\r\n")
	verify(true)
	put("keep", "unrelated")
	verify(false)
	put("keep", "before")
	put("extra", "")
	verify(false)
}
