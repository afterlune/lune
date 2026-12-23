package config

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

type configTestHostProvider struct{ name string }

func (p configTestHostProvider) Name() string { return p.name }

func (configTestHostProvider) CreateResponse(context.Context, publicmodel.ModelRequest, publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return nil, errors.New("unused test provider")
}

func (configTestHostProvider) StreamResponse(context.Context, publicmodel.ModelRequest, publicmodel.ModelProfile, func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	return nil, errors.New("unused test provider")
}

func TestLoadForRuntimeUsesOnlyHostProjectConfig(t *testing.T) {
	project := DefaultProjectConfig()
	project.Runtime.ContextWindow = 64000
	project.Runtime.ReserveOutputTokens = 4096
	project.Runtime.AutoCompact = true
	project.Runtime.AutoCompactThreshold = 0.7
	project.Attachments = AttachmentLimits{MaxFiles: 3, MaxFileBytes: 1048576, MaxTotalBytes: 2097152}
	project.Extensions = map[string]json.RawMessage{"mcp": json.RawMessage(`{"docs":{"transport":"stdio","command":"docs-mcp"}}`)}
	supplied := &publicmodel.Config{
		Providers: map[string]publicmodel.ProviderConfig{
			"vendor": {Protocol: "responses", BaseURL: "https://host.example.test/v1", APIKey: "host-key"},
		},
		Profiles:       map[string]publicmodel.ModelProfile{"main": {Provider: "vendor", Model: "host-model", ContextWindow: 128000}},
		DefaultProfile: "main",
	}

	if _, err := LoadForRuntime(supplied, nil, &project, 2); err == nil || !strings.Contains(err.Error(), "no extension handler is wired") {
		t.Fatalf("LoadForRuntime without validator err = %v, want missing handler error", err)
	}
	validators := map[string]func(json.RawMessage) error{"mcp": func(json.RawMessage) error { return nil }}
	loaded, err := LoadForRuntime(supplied, nil, &project, 2, validators)
	if err != nil {
		t.Fatalf("LoadForRuntime: %v", err)
	}
	if loaded.Runtime.ContextWindow != 64000 || loaded.Runtime.ReserveOutputTokens != 4096 || !loaded.Runtime.AutoCompact || loaded.Runtime.AutoCompactThreshold != 0.7 {
		t.Fatalf("runtime settings = %#v", loaded.Runtime)
	}
	if loaded.Attachments != project.Attachments || !strings.Contains(string(loaded.Extensions["mcp"]), "docs-mcp") {
		t.Fatalf("host project config was not applied: %#v", loaded)
	}
	if loaded.Models.DefaultProfile != "main" || loaded.Runtime.MaxParallelAgents != 2 || loaded.Models.Profiles["main"].Model != "host-model" || loaded.Models.Profiles["main"].ContextWindow != 128000 {
		t.Fatalf("host model settings were not merged: %#v", loaded.ModelConfig())
	}
}

func TestLoadForRuntimeHostProviderCanCompleteProjectCatalog(t *testing.T) {
	project := DefaultProjectConfig()
	project.Models = publicmodel.Config{
		Profiles:       map[string]publicmodel.ModelProfile{"main": {Provider: "host", Model: "host-model"}},
		DefaultProfile: "main",
	}
	provider := configTestHostProvider{name: "host"}
	loaded, err := LoadForRuntime(nil, map[string]publicmodel.Provider{"host": provider}, &project, 0)
	if err != nil {
		t.Fatalf("LoadForRuntime: %v", err)
	}
	if loaded.Models.Profiles["main"].Provider != "host" || loaded.Models.Providers["host"] != (publicmodel.ProviderConfig{}) {
		t.Fatalf("host provider config = %#v", loaded.Models.Providers["host"])
	}
}

func TestLoadForRuntimeRequiresModelsWhenNoHostCatalogExists(t *testing.T) {
	if _, err := LoadForRuntime(nil, nil, nil, 0); err == nil || !strings.Contains(err.Error(), "at least one provider") {
		t.Fatalf("LoadForRuntime error = %v, want missing model catalog", err)
	}
}

func TestLoadRegisteredRequiresExplicitModels(t *testing.T) {
	if _, err := LoadRegistered(nil, nil, nil, 0, nil); err == nil || !strings.Contains(err.Error(), "at least one provider") {
		t.Fatalf("LoadRegistered error = %v, want missing model catalog", err)
	}
}

func TestLoadForRuntimeValidatesHostProjectConfig(t *testing.T) {
	project := DefaultProjectConfig()
	project.Models = publicmodel.Config{
		Providers: map[string]publicmodel.ProviderConfig{
			"vendor": {Protocol: "responses", BaseURL: "https://host.example.test/v1", APIKey: "host-key"},
		},
		Profiles:       map[string]publicmodel.ModelProfile{"main": {Provider: "vendor", Model: "host-model"}},
		DefaultProfile: "main",
	}
	project.Runtime.ContextWindow = -1
	if _, err := LoadForRuntime(nil, nil, &project, 0); err == nil || !strings.Contains(err.Error(), "runtime.contextWindow must not be negative") {
		t.Fatalf("LoadForRuntime error = %v, want project runtime validation", err)
	}
}
