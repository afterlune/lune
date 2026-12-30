package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func cacheSample(n int, input, hit int64) cacheSession {
	var s cacheSession
	for i := 1; i <= n; i++ {
		s.Requests = append(s.Requests, core.UsageRecord{
			Request: i, Available: true, RequestAttempt: 1, AgentID: "lead", Purpose: core.UsagePurposeMain,
			Provider: "host", Model: "actual", ModelProfile: "profile",
			Usage: core.Usage{InputTokens: input, InputTokensDetails: core.TokenInputDetails{
				CacheReported: true, CachedTokens: hit, CacheCreationTokens: 2, CacheWriteTokens: 1,
			}},
		})
	}
	s.Totals = core.UsageTotals{Requests: n, Measured: n, Input: int64(n) * input, Cached: int64(n) * hit, CacheCreation: int64(n) * 2, CacheWrite: int64(n)}
	return s
}

func TestCacheWindowsRequireContinuousMeasuredPrefixes(t *testing.T) {
	key := cacheModel{"host", "actual"}
	for _, tc := range []struct {
		name   string
		change func(*core.UsageRecord)
		reason string
	}{
		{"model", func(r *core.UsageRecord) { r.Model = "different" }, "mixed"},
		{"provider", func(r *core.UsageRecord) { r.Provider = "different" }, "mixed"},
		{"gap", func(r *core.UsageRecord) { r.Request++ }, "incomplete"},
		{"retry", func(r *core.UsageRecord) { r.RequestAttempt = 2 }, "retry"},
		{"subagent", func(r *core.UsageRecord) { r.AgentID = "child" }, "auxiliary"},
		{"compaction", func(r *core.UsageRecord) { r.Purpose = core.UsagePurposeCompaction }, "auxiliary"},
		{"unmeasured", func(r *core.UsageRecord) { r.Available = false }, "unmeasured"},
		{"estimate", func(r *core.UsageRecord) { r.EstimatedInputTokens = 10 }, "unmeasured"},
		{"zero input", func(r *core.UsageRecord) { r.Usage.InputTokens = 0 }, "unmeasured"},
		{"invalid hit", func(r *core.UsageRecord) { r.Usage.InputTokensDetails.CachedTokens = 200 }, "invalid"},
		{"invalid creation", func(r *core.UsageRecord) { r.Usage.InputTokensDetails.CacheCreationTokens = -1 }, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := cacheSample(9, 100, 60)
			tc.change(&s.Requests[4])
			report := cacheReport{}
			if reason := report.observe(s); reason != tc.reason {
				t.Fatalf("reason = %q", reason)
			}
			if len(report) != 1 || len(report[key]) != 2 || report[key][1].samples != 1 || report[key][4].input != 400 {
				t.Fatalf("incorrect windows: %+v", report)
			}
		})
	}
	retried := cacheSample(5, 100, 60)
	retried.Requests[3].RequestID = "repeat"
	retried.Requests[4].RequestID = "repeat"
	retried.Requests[4].RequestAttempt = 2
	attempts := cacheReport{}
	if reason := attempts.observe(retried); reason != "retry" || attempts[key][4].samples != 0 {
		t.Fatal("counted the first attempt of a retried request")
	}
	s := cacheSample(201, 100, 60)
	s.Requests = s.Requests[1:]
	report := cacheReport{}
	if reason := report.observe(s); reason != "incomplete" || len(report) != 0 {
		t.Fatal("tail counted as session start")
	}
	s = cacheSample(8, 100, 60)
	s.Totals.Cached++
	if reason := report.observe(s); reason != "incomplete" || report[key][0].samples != 0 || report[key][8].hit != 480 {
		t.Fatal("session totals were not checked independently of complete windows")
	}
}

func TestCacheReportReadOnlyWeightedUsage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace #1.db")
	if err := runCLI([]string{"cache"}); err == nil {
		t.Fatal("accepted missing --db")
	}
	if err := runCLI([]string{"cache", "--db", path}); err == nil {
		t.Fatal("read a missing database")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created a missing database")
	}
	store, err := session.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	first := cacheSample(8, 100, 0)
	second := cacheSample(6, 300, 240)
	account := cacheSample(1, 100, 50)
	account.Requests[0].Provider = "chatgpt:private-account"
	account.Requests[0].Model = "other"
	account.Requests[0].RequestID = "private-request"
	account.Requests[0].Prefix.Compared = true
	account.Requests[0].Prefix.CommonBytes = 1357
	account.Requests[0].Prefix.Changed = []string{"tools"}
	mixed := cacheSample(2, 100, 0)
	mixed.Requests[0].Model = ""
	for id, s := range map[string]cacheSession{"a": first, "b": second, "c": account, "d": mixed, "archived": first, "child": first} {
		fields := map[string]any{"history": []string{"private-history"}, "usage_requests": []core.UsageRecord{}, "session_usage": s.Totals}
		if id == "archived" {
			fields["archived"] = true
		}
		if id == "child" {
			fields["delegation"] = map[string]any{}
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Create(t.Context(), session.Snapshot{ID: id, Workspace: "test", Data: raw}); err != nil {
			t.Fatal(err)
		}
		for _, record := range s.Requests {
			payload, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			err = store.CommitUsage(t.Context(), id, "test", storage.UsageWrite{Key: storage.UsageKey{RequestID: strconv.Itoa(record.Request)}, Build: func(previous json.RawMessage, _ bool) (storage.UsageChange, error) {
				return storage.UsageChange{Record: payload, Projection: previous, Event: json.RawMessage("{}")}, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	var requests bytes.Buffer
	if err := reportRequests(t.Context(), path, &requests); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(requests.String(), "1357") || !strings.Contains(requests.String(), "wire.tools") || strings.Contains(requests.String(), "private") || strings.Contains(requests.String(), "profile") {
		t.Fatal("unsafe or incomplete request timeline")
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := reportCache(t.Context(), path, &output); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("report modified the database")
	}
	got := strings.Join(strings.Fields(output.String()), " ")
	for _, want := range []string{
		"host actual first-1 2 400 240 160 60.00% 4 2",
		"host actual first-4 2 1600 960 640 60.00% 16 8",
		"host actual first-6 2 2400 1440 960 60.00% 24 12",
		"host actual first-8 1 800 0 800 0.00% 16 8",
		"host actual session 2 2600 1440 1160 55.38% 28 14",
		"other session 1 100 50 50 50.00% 2 1",
		"sessions=4 complete=3 skipped=1 unattributed=1",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
	if strings.Contains(got, "private") || strings.Contains(got, "profile") {
		t.Fatal("unexpected account, profile or history data")
	}
}

func TestCachePhasePreservesTailAndUnknown(t *testing.T) {
	s := cacheSample(203, 100, 0)
	s.Requests[4].Usage.InputTokensDetails.CacheReported = false
	s.Requests[198].Purpose = core.UsagePurposeCompaction
	s.Requests[199].RequestChanges = []string{"history_rebuilt", "after_compaction"}
	s.Requests[200].Failed = true
	s.Requests[201].RequestAttempt = 2
	s.Requests[202].Usage.InputTokensDetails.CachedTokens = 50
	report := cacheReport{}
	if reason := report.observe(s); reason != "cache-unknown" || report[cacheModel{"host", "actual"}][4].input != 400 {
		t.Fatal(reason, report)
	}
	var all cacheSegment
	for _, r := range s.Requests {
		all.addRequest(r)
	}
	if all.input != 20200 || all.hit != 50 || all.Unknown != 1 || all.UnknownInput != 100 || all.Retries != 1 || all.Failures != 1 || cachePhase(s.Requests[198]) != "summary" || cachePhase(s.Requests[199]) != "after-compaction" {
		t.Fatal(all)
	}
}

func TestCacheTimeline(t *testing.T) {
	var timeline cacheTimeline
	for i, tc := range []struct{ exec, task, change, want string }{
		{"a", "1", "", "first"}, {"a", "1", "", "same-turn"}, {"b", "2", "", "cross-turn"},
		{"c", "3", "summary", "summary"}, {"b", "4", "", "resumed"},
		{"b", "4", "after_compaction", "after-compaction"}, {"b", "4", "aux", "auxiliary"},
		{"b", "4", "", "same-turn"}, {"b", "4", "retry", "retry"}, {"b", "4", "model_changed", "model-change"},
		{"", "", "", "unknown"},
	} {
		r := core.UsageRecord{Request: i + 1, ExecutionID: tc.exec, TaskID: tc.task, AgentID: "lead", Purpose: core.UsagePurposeMain}
		switch tc.change {
		case "summary":
			r.Purpose = core.UsagePurposeCompaction
		case "aux":
			r.AgentID = "other"
		case "retry":
			r.RequestAttempt = 2
		default:
			r.RequestChanges = []string{tc.change}
		}
		if got := timeline.phase(&r); got != tc.want {
			t.Fatalf("request %d got %q want %q", i+1, got, tc.want)
		}
	}
}
