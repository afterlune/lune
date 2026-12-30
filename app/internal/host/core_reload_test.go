package core

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	projectconfig "github.com/afterlune/lune/app/internal/host/internal/config"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

func TestCoreReloadProjectConfigUpdatesWithoutDroppingSubscription(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	writeSettingsConfig(t, workspace, "http://127.0.0.1:1")
	validators := map[string]func(json.RawMessage) error{
		"subagent": func(raw json.RawMessage) error {
			var cfg struct {
				MaxChildren int `json:"maxChildrenPerAgent"`
			}
			if err := json.Unmarshal(raw, &cfg); err != nil {
				return err
			}
			if cfg.MaxChildren < 0 {
				return errors.New("negative maxChildrenPerAgent")
			}
			return nil
		},
	}
	client, err := newRuntimeTestCore(Config{
		Workspace:                 workspace,
		StateDir:                  stateDir,
		ProjectConfig:             loadRuntimeTestProject(t, workspace),
		ExtensionConfigValidators: validators,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close(context.Background()) })

	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	sr, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatalf("OpenSessionRuntime: %v", err)
	}
	t.Cleanup(func() { _ = sr.Close(context.Background()) })

	subCtx, cancelSub := context.WithCancel(context.Background())
	t.Cleanup(cancelSub)
	events, err := sr.SubscribeEventsWithReplayComplete(subCtx, 0)
	if err != nil {
		t.Fatalf("SubscribeEventsWithReplayComplete: %v", err)
	}
	select {
	case ev, ok := <-events:
		if !ok || ev.Kind != EventRuntimeReplayComplete {
			t.Fatalf("first event = (%#v, %v), want replay complete", ev, ok)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for replay complete")
	}

	loaded, err := projectconfig.Load(filepath.Join(workspace, projectconfig.FileName))
	if err != nil {
		t.Fatalf("load project config: %v", err)
	}
	next := loaded.ProjectConfig
	next.Models.Profiles["beta"] = publicmodel.ModelProfile{Provider: "provider-a", Model: "beta-model", DisplayName: "Beta"}
	next.Runtime.MaxParallelAgents = 6
	next.Attachments.MaxFiles = 9
	next.Extensions = map[string]json.RawMessage{
		"subagent": json.RawMessage(`{"maxChildrenPerAgent":3}`),
	}

	res, err := client.ReloadProjectConfig(context.Background(), next, "custom instructions")
	if err != nil {
		t.Fatalf("ReloadProjectConfig: %v", err)
	}
	if !res.Reloaded {
		t.Fatalf("ReloadProjectConfig result = %#v, want Reloaded=true", res)
	}

	// Verify live event arrives and subscription stays open.
	select {
	case ev, ok := <-events:
		if !ok || ev.Kind != EventConfigReloaded {
			t.Fatalf("reload event = (%#v, %v), want %q", ev, ok, EventConfigReloaded)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for EventConfigReloaded")
	}

	if got, ok := client.ExtensionConfig("subagent"); !ok || string(got) != `{"maxChildrenPerAgent":3}` {
		t.Fatalf("ExtensionConfig(subagent) = (%q, %v)", got, ok)
	}
	if got := client.MaxParallelAgents(); got != 6 {
		t.Fatalf("MaxParallelAgents after reload = %d, want 6", got)
	}
	if got := client.ProjectAttachmentLimits(); got.MaxFiles != 9 {
		t.Fatalf("ProjectAttachmentLimits after reload = %#v, want MaxFiles=9", got)
	}
	if got := client.ListModelProfiles(); len(got) != 3 {
		t.Fatalf("ListModelProfiles count = %d, want 3 (%#v)", len(got), got)
	}

	// Reject unhandled extension sections during reload.
	unhandled := next
	unhandled.Extensions = map[string]json.RawMessage{"unwired": json.RawMessage(`{"x":1}`)}
	if _, err := client.ReloadProjectConfig(context.Background(), unhandled, ""); err == nil {
		t.Fatal("expected ReloadProjectConfig to reject unwired extension config")
	}

	// Simulate an active task: kernel updates apply concurrently.
	client.mu.Lock()
	client.tasks.start(TaskState{SessionID: saved.ID, TaskID: "busy-task", Status: TaskRunning}, nil)
	client.mu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = client.ListModelProfiles()
			_ = client.ExecutionDefaults()
			_ = client.MaxParallelAgents()
			_ = client.ProjectAttachmentLimits()
		}()
	}

	nextAttachments := next
	nextAttachments.Attachments.MaxFiles = 12
	attachRes, err := client.ReloadProjectConfig(context.Background(), nextAttachments, "")
	wg.Wait()
	if err != nil || !attachRes.Reloaded {
		t.Fatalf("attachment ReloadProjectConfig = %#v, err=%v", attachRes, err)
	}
	if got := client.ProjectAttachmentLimits(); got.MaxFiles != 12 {
		t.Fatalf("attachment limits did not update while busy: %#v", got)
	}
	select {
	case ev, ok := <-events:
		if !ok || ev.Kind != EventConfigReloaded {
			t.Fatalf("attachment reload event = (%#v, %v), want %q", ev, ok, EventConfigReloaded)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for EventConfigReloaded on attachment swap")
	}

	client.mu.Lock()
	client.tasks.end(saved.ID, "busy-task")
	client.mu.Unlock()
}

func TestQueuedTurnFreezesProfileAndRefusesAccountChange(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	writeSettingsConfig(t, dir, "http://127.0.0.1:1")
	client := openSettingsCore(t, dir, t.TempDir())
	session, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	req, _, err := client.prepareTurnRequest(ctx, session.ID, TurnRequest{Input: mustSettingsTaskInput(t, "queued"), PermissionMode: PermissionReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	if err = client.SetSessionSettings(ctx, session.ID, SessionSettings{ModelProfile: "review", ReasoningEffort: "high"}); err != nil {
		t.Fatal(err)
	}
	setup, err := client.prepareTaskRun(ctx, session.ID, "queued", req)
	if err != nil {
		t.Fatal(err)
	}
	if setup.settings.ModelProfile != "primary" || setup.settings.ReasoningEffort == "high" || setup.taskOptions.PermissionOverride != string(PermissionReadOnly) {
		t.Fatal("queued task inherited later session changes")
	}
	project := loadSettingsProject(t, dir)
	p := project.Models.Providers["provider-a"]
	p.APIKey = project.Models.Providers["provider-b"].APIKey
	project.Models.Providers["provider-a"] = p
	if _, err = client.ReloadProjectConfig(ctx, *project, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = client.prepareTaskRun(ctx, session.ID, "queued", req); err == nil {
		t.Fatal("queued task changed accounts")
	}
}

func TestReloadUsesFrozenHostBindings(t *testing.T) {
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &scriptedHostProvider{})
	c, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	cfg.ModelConfig.DefaultProfile = "missing"
	delete(cfg.ModelConfig.Profiles, "host")
	delete(cfg.ModelProviders, "host")
	project := DefaultProjectConfig()
	if _, err = c.ReloadProjectConfig(t.Context(), project, "first"); err != nil {
		t.Fatal(err)
	}
	first := c.currentConfig()
	if first.models.DefaultModel() != "host" || first.personalInstructions != "first" {
		t.Fatal("host bindings changed")
	}
	failure := errors.New("candidate rejected")
	if _, err = c.ReloadWithExtensions(t.Context(), project, "second", func(AttachmentLimits) error { return failure }); !errors.Is(err, failure) || first != c.currentConfig() {
		t.Fatal("published failed candidate", err)
	}
}

func TestModelLimitsFollowReloadOnlyForNewTurns(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	writeSettingsConfig(t, dir, "http://127.0.0.1:1")
	c := openSettingsCore(t, dir, t.TempDir())
	s, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	project := loadSettingsProject(t, dir)
	change := func(window, output int64) {
		p := project.Models.Profiles["primary"]
		p.ContextWindow, p.MaxOutputTokens = window, output
		project.Models.Profiles["primary"] = p
		if _, err := c.ReloadProjectConfig(ctx, *project, ""); err != nil {
			t.Fatal(err)
		}
	}
	prepare := func() storedTurnRequest {
		req, _, err := c.prepareTurnRequest(ctx, s.ID, TurnRequest{Input: mustSettingsTaskInput(t, "test")})
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	change(272000, 16000)
	first := prepare()
	change(1000000, 32000)
	for i, req := range []storedTurnRequest{first, prepare()} {
		setup, err := c.prepareTaskRun(ctx, s.ID, "queued", req)
		if err != nil {
			t.Fatal(err)
		}
		if setup.taskOptions.MaxOutputTokens != []int64{16000, 32000}[i] || setup.taskOptions.ContextWindow != []int64{272000, 1000000}[i] {
			t.Fatal("incorrect frozen limits", i)
		}
	}
	saved, err := c.GetSession(ctx, s.ID)
	if err != nil || saved.Settings.MaxOutputTokens != nil || saved.Settings.ContextWindow != nil {
		t.Fatal("Auto was pinned to session", err)
	}
}
