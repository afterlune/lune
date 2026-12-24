package core_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	runtime "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
)

func TestRuntimeRegistersProtocolAndRejectsInvalidReload(t *testing.T) {
	provider := &hostProvider{}
	provider.calls.Store(1)
	profile := model.ModelProfile{Provider: "host", Model: "one"}
	project := runtime.DefaultProjectConfig()
	project.Models = model.Config{
		Providers: map[string]model.ProviderConfig{"host": {Protocol: "test-protocol"}},
		Profiles:  map[string]model.ModelProfile{"test": profile}, DefaultProfile: "test",
	}
	adapter := model.ProtocolAdapter{Protocol: "test-protocol", DefaultBaseURL: "https://registered.example", NewProvider: func(name string, cfg model.ProviderConfig) (model.Provider, error) {
		if name != "host" || cfg.BaseURL != "https://registered.example" {
			t.Errorf("factory received %q with base URL %q", name, cfg.BaseURL)
		}
		return provider, nil
	}}
	config := runtime.Config{Workspace: t.TempDir(), ProjectConfig: &project}
	if core, err := runtime.New(config); err == nil {
		_ = core.Close(t.Context())
		t.Fatal("accepted an unregistered protocol")
	}
	config.ProtocolAdapters = []model.ProtocolAdapter{adapter, adapter}
	if core, err := runtime.New(config); err == nil || !strings.Contains(err.Error(), "duplicate") {
		if err == nil {
			_ = core.Close(t.Context())
		}
		t.Fatalf("duplicate protocol = %v", err)
	}
	config.ProtocolAdapters = []model.ProtocolAdapter{adapter}
	core, err := runtime.New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close(context.Background())
	next := project
	next.Models.Providers = map[string]model.ProviderConfig{"host": {Protocol: "unknown"}}
	if _, err := core.ReloadProjectConfig(t.Context(), next, ""); err == nil {
		t.Fatal("reload accepted unregistered protocol")
	}
	session, err := core.CreateSession(t.Context(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	input, err := runtime.NewTaskInput("hello")
	if err != nil {
		t.Fatal(err)
	}
	first, err := core.RunTask(t.Context(), runtime.TaskRequest{SessionID: session.ID, Input: input})
	if err != nil || first.Status != runtime.TaskCompleted {
		t.Fatalf("old catalog failed after invalid reload: %#v %v", first, err)
	}
	next.Models.Providers = project.Models.Providers
	profile.Model = "two"
	next.Models.Profiles = map[string]model.ModelProfile{"test": profile}
	if _, err := core.ReloadProjectConfig(t.Context(), next, ""); err != nil {
		t.Fatal(err)
	}
	if models := core.ListModelProfiles(); len(models) != 1 || models[0].Model != "two" {
		t.Fatalf("reloaded profiles: %#v", models)
	}
}

func TestRejectTypedNilModel(t *testing.T) {
	var missing *hostProvider
	project := runtime.DefaultProjectConfig()
	project.Models = model.Config{DefaultProfile: "main", Profiles: map[string]model.ModelProfile{"main": {Provider: "host", Model: "mock"}}, Providers: map[string]model.ProviderConfig{"host": {Protocol: "mock"}}}
	cfg := runtime.Config{Workspace: t.TempDir(), ProjectConfig: &project}
	cfg.ProtocolAdapters = []model.ProtocolAdapter{{Protocol: "mock", NewProvider: func(string, model.ProviderConfig) (model.Provider, error) { return missing, nil }}}
	for _, override := range []bool{false, true} {
		if override {
			cfg.ModelProviders = map[string]model.Provider{"host": missing}
		}
		if c, err := runtime.New(cfg); err == nil {
			c.Close(t.Context())
			t.Errorf("accepted nil model (override=%v)", override)
		}
	}
}
