package config

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune/core/internal/model"
	publicmodel "github.com/afterlune/lune/core/model"
)

func TestValidateRejectsNonFiniteAutoCompactThreshold(t *testing.T) {
	base := Config{ProjectConfig: ProjectConfig{
		Models: publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"provider": {Protocol: "responses", BaseURL: "https://example.test", APIKey: "key"}},
			Profiles:       map[string]publicmodel.ModelProfile{"main": {Provider: "provider", Model: "model"}},
			DefaultProfile: "main",
		},
		Runtime: RuntimeConfig{AutoCompact: true},
	}}
	for _, threshold := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		config := base
		config.Runtime.AutoCompactThreshold = threshold
		if err := config.Validate(); err == nil {
			t.Errorf("Validate accepted non-finite autoCompactThreshold %v", threshold)
		}
	}
}

func TestLoadAllowsProviderWithoutAPIKey(t *testing.T) {
	config, err := Load(writeConfig(t, `{"models":{"providers":{"local":{"protocol":"responses","baseURL":"https://example.com"}},"profiles":{"main":{"provider":"local","model":"model"}},"defaultProfile":"main"},"runtime":{}}`))
	if err != nil {
		t.Fatalf("Load unauthenticated provider: %v", err)
	}
	if config.Models.Providers["local"].APIKey != "" {
		t.Fatalf("API key = %q, want empty", config.Models.Providers["local"].APIKey)
	}
}

func writeConfig(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadProjectConfigAndApplyDefaults(t *testing.T) {
	path := writeConfig(t, `{
		"models": {
			"providers": {"vendor-a": {"protocol":"responses","baseURL":"https://example.com","apiKey":"key","serverCompaction":true}},
			"profiles": {"lead": {"provider":"vendor-a","model":"model-a"}},
			"defaultProfile":"lead"
		},
		"runtime": {"contextWindow": 128000, "autoCompact": true, "reserveOutputTokens": 4096},
		"attachments": {"maxFiles": 4, "maxFileBytes": 1048576, "maxTotalBytes": 4194304},
		"extensions": {"custom": {"enabled": true}}
	}`)
	config, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if config.Runtime.ContextWindow != 128000 || config.Runtime.ReserveOutputTokens != 4096 {
		t.Fatalf("context settings = (%d, %d)", config.Runtime.ContextWindow, config.Runtime.ReserveOutputTokens)
	}
	if !config.Models.Providers["vendor-a"].ServerCompaction {
		t.Fatal("serverCompaction capability was not loaded")
	}
	if !config.Runtime.AutoCompact || config.Runtime.AutoCompactThreshold != 0.8 {
		t.Fatalf("auto compact = (%v, %v), want true and 0.8", config.Runtime.AutoCompact, config.Runtime.AutoCompactThreshold)
	}
	if config.Attachments.MaxFiles != 4 || config.Attachments.MaxFileBytes != 1048576 || config.Attachments.MaxTotalBytes != 4194304 {
		t.Fatalf("attachment limits = %#v", config.Attachments)
	}
	if string(config.Extensions["custom"]) != `{"enabled": true}` {
		t.Fatalf("extensions[custom] = %q", config.Extensions["custom"])
	}
	modelConfig := config.ModelConfig()
	if modelConfig.DefaultModel != "lead" || modelConfig.ParallelLimit() != model.DefaultMaxParallelAgents {
		t.Fatalf("model config = %#v", modelConfig)
	}
}

func TestValidateExtensionsRequiresRegisteredValidator(t *testing.T) {
	ext := map[string]json.RawMessage{
		"custom": json.RawMessage(`{"enabled":true}`),
	}
	cloned := CloneExtensions(ext)
	cloned["custom"][0] = '['
	if string(ext["custom"]) != `{"enabled":true}` {
		t.Fatal("CloneExtensions shared backing slice")
	}

	if err := ValidateExtensions(ext, nil); err == nil || !strings.Contains(err.Error(), "no extension handler is wired") {
		t.Fatalf("expected missing validator error, got %v", err)
	}
	if err := ValidateExtensions(ext, map[string]func(json.RawMessage) error{
		"custom": func(json.RawMessage) error { return errors.New("bad value") },
	}); err == nil || !strings.Contains(err.Error(), "bad value") {
		t.Fatalf("expected validator error, got %v", err)
	}
	if err := ValidateExtensions(ext, map[string]func(json.RawMessage) error{
		"custom": func(raw json.RawMessage) error { return nil },
	}); err != nil {
		t.Fatalf("expected valid extension to pass, got %v", err)
	}
	if err := ValidateExtensions(map[string]json.RawMessage{"custom": json.RawMessage(`null`)}, nil); err != nil {
		t.Fatalf("null extension section should be ignored, got %v", err)
	}
}

func TestLoadReportsLegacyFieldsWithMigrationHint(t *testing.T) {
	path := writeConfig(t, `{
		"models": {"providers": {}, "profiles": {}, "defaultProfile": ""},
		"runtime": {"maxTeamChildrenPerAgent": 3, "maxTeamDepth": 2, "commandOutputMaxLines": 200},
		"mcpServers": {"docs": {"transport": "stdio", "command": "docs-mcp"}}
	}`)
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected legacy config fields error")
	}
	for _, want := range []string{
		"mcpServers -> extensions.mcp",
		"runtime.maxTeamChildrenPerAgent -> extensions.team.maxChildrenPerAgent",
		"runtime.maxTeamDepth -> extensions.team.maxDepth",
		"runtime.commandOutputMaxLines -> extensions.coding.commandOutputMaxLines",
		"lune migrate --config",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
}

func TestLoadProjectConfigEnablesAutoCompactionByDefault(t *testing.T) {
	config, err := Load(writeConfig(t, `{
		"models":{"providers":{"deepseek":{"protocol":"responses","baseURL":"https://example.com","apiKey":"key"}},"profiles":{"lead":{"provider":"deepseek","model":"model-a"}},"defaultProfile":"lead"},
		"runtime":{}
	}`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if config.Runtime.ContextWindow != 0 || config.Runtime.ReserveOutputTokens != 0 || !config.Runtime.AutoCompact || config.Runtime.AutoCompactThreshold != 0.8 {
		t.Fatalf("project defaults = %#v, want auto compaction enabled at 0.8 with no guessed context window", config)
	}
	if config.Attachments != (AttachmentLimits{}) {
		t.Fatalf("unset attachment configuration = %#v", config.Attachments)
	}
}

func TestLoadProjectConfigPreservesExplicitAutoCompactOff(t *testing.T) {
	config, err := Load(writeConfig(t, `{
		"models":{"providers":{"deepseek":{"protocol":"responses","baseURL":"https://example.com","apiKey":"key"}},"profiles":{"lead":{"provider":"deepseek","model":"model-a"}},"defaultProfile":"lead"},
		"runtime":{"autoCompact":false}
	}`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if config.Runtime.AutoCompact || config.Runtime.AutoCompactThreshold != 0 {
		t.Fatalf("explicit autoCompact:false changed to %#v", config.Runtime)
	}
}

func TestLoadRejectsLegacyFlatConfig(t *testing.T) {
	_, err := Load(writeConfig(t, `{"providers":{},"models":{},"defaultModel":"main","contextWindow":64000}`))
	if err == nil || !strings.Contains(err.Error(), "expected the grouped models/runtime config format") {
		t.Fatalf("Load error = %v, want a grouped-format migration message", err)
	}
}

func TestLoadRejectsUnknownAndInvalidFields(t *testing.T) {
	baseCatalog := `"models":{"providers":{"deepseek":{"protocol":"responses","baseURL":"https://example.com","apiKey":"key"}},"profiles":{"lead":{"provider":"deepseek","model":"m"}},"defaultProfile":"lead"}`
	base := baseCatalog + `,"runtime":{}`
	runtimeConfig := func(fields string) string { return `{` + baseCatalog + `,"runtime":{` + fields + `}}` }
	cases := []struct {
		name string
		data string
		want string
	}{
		{"unknown top-level", `{` + base + `,"mispelled":true}`, "unknown field"},
		{"legacy top-level mcpServers rejected", `{` + base + `,"mcpServers":{}}`, "extensions.mcp"},
		{"unknown provider field", `{"models":{"providers":{"deepseek":{"protocol":"responses","baseURL":"https://example.com","apiKey":"key","endpoint":"x"}},"profiles":{"lead":{"provider":"deepseek","model":"m"}},"defaultProfile":"lead"},"runtime":{}}`, "unknown field"},
		{"modelId alias", `{"models":{"providers":{"deepseek":{"protocol":"responses","baseURL":"https://example.com","apiKey":"key"}},"profiles":{"lead":{"provider":"deepseek","modelId":"m"}},"defaultProfile":"lead"},"runtime":{}}`, "unknown field"},
		{"unknown attachment field", `{` + base + `,"attachments":{"maxFileSize":12}}`, "unknown field"},
		{"bad default profile", `{"models":{"providers":{"deepseek":{"protocol":"responses","baseURL":"https://example.com","apiKey":"key"}},"profiles":{"lead":{"provider":"deepseek","model":"m"}},"defaultProfile":"other"},"runtime":{}}`, "does not name"},
		{"legacy apikey", `{` + base + `,"apikey":"key"}`, "unknown field"},
		{"negative context window", runtimeConfig(`"contextWindow":-1`), "runtime.contextWindow must not be negative"},
		{"negative reserved tokens", runtimeConfig(`"reserveOutputTokens":-1`), "runtime.reserveOutputTokens must not be negative"},
		{"reserved tokens exceed window", runtimeConfig(`"contextWindow":1000,"reserveOutputTokens":1000`), "must be smaller than runtime.contextWindow"},
		{"threshold below zero", runtimeConfig(`"autoCompactThreshold":-0.1`), "between 0 and 1"},
		{"threshold above one", runtimeConfig(`"autoCompactThreshold":1.1`), "between 0 and 1"},
		{"negative max files", `{` + base + `,"attachments":{"maxFiles":-1}}`, "attachments.maxFiles must not be negative"},
		{"negative file size", `{` + base + `,"attachments":{"maxFileBytes":-1}}`, "attachments.maxFileBytes must not be negative"},
		{"negative total size", `{` + base + `,"attachments":{"maxTotalBytes":-1}}`, "attachments.maxTotalBytes must not be negative"},
		{"wrong field type", runtimeConfig(`"contextWindow":"large"`), "cannot unmarshal string"},
		{"padded extension key", `{` + base + `,"extensions":{" bad ":{}}}`, "non-empty and unpadded"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, test.data))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Load error = %v, want text %q", err, test.want)
			}
		})
	}
}
