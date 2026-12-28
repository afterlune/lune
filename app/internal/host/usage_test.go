package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func TestAgentUsageTotalsOutliveRecentRequestLimit(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	workspace, stateDir := t.TempDir(), t.TempDir()
	writeSettingsConfig(t, workspace, server.URL)
	client := openSettingsCore(t, workspace, stateDir)
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	usage := Usage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12, InputTokensDetails: TokenInputDetails{CachedTokens: 4}}
	for request := 0; request < 351; request++ {
		agentID := "lead"
		if request%2 == 1 {
			agentID = "research"
		}
		if err := client.recordUsageForAgent(context.Background(), saved.ID, usage, agentID, agentID, "provider", agentID+"-model", 64000, 0, UsagePurposeMain); err != nil {
			t.Fatalf("record usage request %d: %v", request+1, err)
		}
	}

	restored, err := client.GetSession(context.Background(), saved.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if len(restored.UsageRequests) != 200 || restored.SessionUsage.Requests != 351 {
		t.Fatalf("recent requests=%d session requests=%d, want 200 and 351", len(restored.UsageRequests), restored.SessionUsage.Requests)
	}
	if restored.TaskUsage.Requests != 351 || restored.TaskUsage.Total != 351*12 || restored.TaskUsage.Cached != 351*4 || restored.TaskUsage.CacheInput != 351*10 || restored.SessionUsage.CacheInput != 351*10 {
		t.Fatalf("task counters lost evicted requests: %+v", restored.TaskUsage)
	}
	if !restored.AgentUsageComplete || restored.AgentUsage["lead"].Requests != 176 || restored.AgentUsage["research"].Requests != 175 {
		t.Fatalf("agent usage totals = %#v complete=%v", restored.AgentUsage, restored.AgentUsageComplete)
	}
	for agentID, wantRequests := range map[string]int{"lead": 176, "research": 175} {
		totals := restored.AgentUsage[agentID]
		if totals.Measured != wantRequests || totals.Input != int64(wantRequests*10) || totals.Output != int64(wantRequests*2) || totals.Cached != int64(wantRequests*4) {
			t.Errorf("%s totals = %#v, want %d measured requests", agentID, totals, wantRequests)
		}
	}
	runtime, err := client.OpenSessionRuntimeReadOnly(t.Context(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close(context.Background())
	events, err := runtime.RecentRuntimeEvents(t.Context(), 1)
	if err != nil || len(events) != 1 || events[0].UsageUpdate == nil {
		t.Fatal("missing usage event", err)
	}
	update := events[0].UsageUpdate
	if update.Record.Request != 351 || update.Session.Requests != 351 || update.Session.Total != restored.SessionUsage.Total || update.Task.Total != restored.TaskUsage.Total || update.Agent.Requests != 176 || restored.UsageRequests[0].Request != 152 {
		t.Fatal("live totals do not agree with the persisted usage suffix")
	}
	if restored.UsageRequests[len(restored.UsageRequests)-1].Purpose != UsagePurposeMain {
		t.Fatalf("usage purpose = %q, want %q", restored.UsageRequests[len(restored.UsageRequests)-1].Purpose, UsagePurposeMain)
	}
}

func TestForkSessionStartsFreshAgentUsageTotals(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	workspace, stateDir := t.TempDir(), t.TempDir()
	writeSettingsConfig(t, workspace, server.URL)
	client := openSettingsCore(t, workspace, stateDir)
	parent, err := client.CreateSession(context.Background(), json.RawMessage(`[{"type":"message","role":"user","content":"prior conversation"}]`))
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := client.recordUsageForAgent(context.Background(), parent.ID, Usage{InputTokens: 12, TotalTokens: 12}, "lead", "primary", "provider-a", "deepseek-main", 64000, 0); err != nil {
		t.Fatalf("record parent usage: %v", err)
	}

	branch, err := client.ForkSession(context.Background(), parent.ID)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if !branch.AgentUsageComplete || len(branch.AgentUsage) != 0 || branch.SessionUsage.Requests != 0 {
		t.Fatalf("fork usage = agent %#v complete=%v session %#v", branch.AgentUsage, branch.AgentUsageComplete, branch.SessionUsage)
	}
	if branch.History == nil || string(branch.History) == "null" {
		t.Fatalf("fork history was not preserved: %s", branch.History)
	}
}

func TestUsageRequestUsesEstimateOnlyWhenInputUsageIsMissing(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	workspace, stateDir := t.TempDir(), t.TempDir()
	writeSettingsConfig(t, workspace, server.URL)
	client := openSettingsCore(t, workspace, stateDir)
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := client.recordUsageForAgent(context.Background(), saved.ID,
		Usage{OutputTokens: 4, TotalTokens: 4}, "lead", "primary", "provider-a", "model-a", 64000, 123); err != nil {
		t.Fatalf("record missing-input usage: %v", err)
	}
	if err := client.recordUsageForAgent(context.Background(), saved.ID,
		Usage{InputTokens: 100, OutputTokens: 4}, "lead", "primary", "provider-a", "model-a", 64000, 999); err != nil {
		t.Fatalf("record measured-input usage: %v", err)
	}
	restored, err := client.GetSession(context.Background(), saved.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if len(restored.UsageRequests) != 2 || restored.UsageRequests[0].EstimatedInputTokens != 123 ||
		restored.UsageRequests[1].EstimatedInputTokens != 0 || restored.UsageRequests[1].Usage.InputTokens != 100 || restored.UsageRequests[1].Usage.TotalTokens != 104 {
		t.Fatalf("usage requests = %#v; server input should win and estimates stay separate", restored.UsageRequests)
	}
	if restored.SessionUsage.Input != 100 || restored.SessionUsage.EstimatedInput != 123 || restored.SessionUsage.Measured != 2 {
		t.Fatalf("session measured totals = %#v; estimates must not enter totals", restored.SessionUsage)
	}
}

func TestOnAgentUsageContextEmitsRequestDurationMs(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	workspace, stateDir := t.TempDir(), t.TempDir()
	writeSettingsConfig(t, workspace, server.URL)
	client := openSettingsCore(t, workspace, stateDir)
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	rt, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatalf("OpenSessionRuntime: %v", err)
	}
	subCtx, cancel := context.WithCancel(context.Background())
	events, err := rt.SubscribeEvents(subCtx, 0)
	if err != nil {
		cancel()
		t.Fatalf("SubscribeEvents: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		for range events {
		}
	})

	ctx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{SessionID: saved.ID, TaskID: "task-1"})
	ctx = modelruntime.WithUsagePurpose(ctx, UsagePurposeMain)
	ctx = modelruntime.WithUsageTiming(ctx, modelruntime.UsageTiming{RequestDuration: 425 * time.Millisecond})
	client.onAgentUsageContext(ctx, model.ResponseUsage{InputTokens: 10, OutputTokens: 85, TotalTokens: 95}, "lead", "primary", "provider-a", "model-a", 0)

	deadline := time.After(time.Second)
	for {
		select {
		case ev := <-events:
			if ev.Kind == EventUsage {
				if u := ev.UsageUpdate; u == nil || u.Record.Request != 1 || u.Agent.Output != 85 || u.Session.Total != 95 || u.Task.Input != 10 || u.RecentLimit != recentUsageLimit {
					t.Fatal("missing usage projection")
				}
				if ev.RequestDurationMs != 425 || ev.Usage.OutputTokens != 85 {
					t.Fatalf("usage event = %#v, want requestDurationMs=425 outputTokens=85", ev)
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for EventUsage")
		}
	}
}
