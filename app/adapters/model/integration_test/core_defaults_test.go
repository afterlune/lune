package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	modeladapters "github.com/afterlune/lune/app/adapters/model"
	"github.com/afterlune/lune/app/adapters/model/anthropic"
	"github.com/afterlune/lune/app/adapters/model/responses"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
)

func TestCoreDefaultAssemblyAndStartupOverrides(t *testing.T) {
	ctx := t.Context()
	project := core.DefaultProjectConfig()
	project.Models = model.Config{
		Providers: map[string]model.ProviderConfig{
			"host":  {Protocol: responses.Protocol, BaseURL: "https://responses.example"},
			"other": {Protocol: anthropic.Protocol, BaseURL: "https://messages.example"},
		},
		Profiles: map[string]model.ModelProfile{
			"main":      {Provider: "host", Model: "one"},
			"secondary": {Provider: "other", Model: "two", MaxOutputTokens: 64},
		},
		DefaultProfile: "main",
	}
	config := core.Config{Workspace: t.TempDir(), ProjectConfig: &project, ProtocolAdapters: modeladapters.Adapters()}
	client, err := core.New(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Close(ctx); err != nil {
		t.Fatal(err)
	}

	provider := &hostProvider{toolName: "read_file"}
	replacement := &hostTool{name: "read_file"}
	config.Tools = []tool.Registration{{Tool: replacement, Metadata: tool.Metadata{
		Category:        tool.Category{Name: "host", Description: "Host tools"},
		PermissionClass: tool.PermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true,
	}}}
	var factoryCalls int
	overrides, err := modeladapters.WithOverrides([]model.ProtocolAdapter{{
		Protocol: responses.Protocol,
		NewProvider: func(name string, _ model.ProviderConfig) (model.Provider, error) {
			factoryCalls++
			return provider, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	config.ProtocolAdapters = overrides

	client, err = core.New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())
	if factoryCalls != 1 {
		t.Fatalf("startup did not use the supplied protocol factory: calls=%d", factoryCalls)
	}
	colliding := config.Tools[0]
	if err := client.ReplaceToolGroup("another-source", []tool.Registration{colliding}); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("duplicate tool registration was not rejected: %v", err)
	}
	session, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	input, err := core.NewTaskInput("Read through the host tool")
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input})
	if err != nil || result.Status != core.TaskCompleted || replacement.calls.Load() != 1 {
		t.Fatalf("replacement tool calls=%d, status=%s, error=%v", replacement.calls.Load(), result.Status, err)
	}

	// Mutating the caller's adapter slice after New must not affect reload.
	config.ProtocolAdapters[0].NewProvider = func(string, model.ProviderConfig) (model.Provider, error) {
		return nil, errors.New("changed caller's adapter slice")
	}
	changed := core.DefaultProjectConfig()
	changed.Models = project.Models
	if _, err := client.ReloadProjectConfig(ctx, changed, ""); err != nil {
		t.Fatal(err)
	}
	if factoryCalls != 2 {
		t.Fatalf("reload did not reuse registered protocol factory: calls=%d", factoryCalls)
	}
	if err := client.Close(ctx); err != nil {
		t.Fatal(err)
	}

	config.Tools = append(config.Tools, config.Tools[0])
	if invalid, err := core.New(config); err == nil || !strings.Contains(err.Error(), "already registered") {
		if invalid != nil {
			_ = invalid.Close(context.Background())
		}
		t.Fatalf("duplicate startup tool error = %v", err)
	}
}
