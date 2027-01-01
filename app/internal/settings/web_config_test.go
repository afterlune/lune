package settings

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/afterlune/lune/app/internal/bootstrap"
)

func TestWebConfigUnifiedSQLiteAndInheritance(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Empty DB yields configured=false gracefully.
	workspace := t.TempDir()
	if _, configured, err := store.EffectiveWebConfig(workspace); err != nil || configured {
		t.Fatalf("empty EffectiveWebConfig = (%v, %v), want (false, nil)", configured, err)
	}

	// Save global provider + model + API key -> stored in DB, redacted in WebConfig, restored in EffectiveWebConfig.
	err = store.SaveWebConfig("", testConfigRevision(t, store, ""), map[string]any{
		"models": map[string]any{
			"providers": map[string]any{
				"deepseek": map[string]any{
					"protocol": "responses",
					"baseURL":  "https://api.deepseek.com",
					"apiKey":   "sk-test-secret",
				},
			},
			"profiles": map[string]any{
				"chat": map[string]any{
					"provider":    "deepseek",
					"model":       "deepseek-chat",
					"displayName": "DeepSeek V3",
				},
			},
			"defaultProfile": "chat",
		},
	}, "")
	if err != nil {
		t.Fatalf("SaveWebConfig global: %v", err)
	}

	view, err := store.WebConfig("")
	if err != nil {
		t.Fatal(err)
	}
	encodedView, _ := json.Marshal(view.Document)
	if string(encodedView) == "" || len(view.SavedKeys) != 1 || view.SavedKeys[0] != "deepseek" {
		t.Fatalf("WebConfig view unexpected: %#v", view)
	}
	if _, hasAPIKey := view.Document["models"].(map[string]any)["providers"].(map[string]any)["deepseek"].(map[string]any)["apiKey"]; hasAPIKey {
		t.Fatal("WebConfig leaked apiKey in public document")
	}

	// Update omitting apiKey keeps existing secret.
	err = store.SaveWebConfig("", testConfigRevision(t, store, ""), map[string]any{
		"models": map[string]any{
			"providers": map[string]any{
				"deepseek": map[string]any{
					"protocol": "responses",
					"baseURL":  "https://api.deepseek.com",
				},
			},
			"profiles": map[string]any{
				"chat": map[string]any{
					"provider": "deepseek",
					"model":    "deepseek-chat",
				},
			},
			"defaultProfile": "chat",
		},
	}, "")
	if err != nil {
		t.Fatalf("update without apiKey: %v", err)
	}

	cfg, configured, err := store.EffectiveWebConfig(workspace)
	if err != nil || !configured {
		t.Fatalf("EffectiveWebConfig = (%v, %v)", configured, err)
	}
	if cfg.Models.Providers["deepseek"].APIKey != "sk-test-secret" {
		t.Fatalf("APIKey = %q, want sk-test-secret", cfg.Models.Providers["deepseek"].APIKey)
	}

	// Workspace override + reset.
	err = store.SaveWebConfig(workspace, testConfigRevision(t, store, workspace), map[string]any{
		"models": map[string]any{
			"providers": map[string]any{
				"deepseek": map[string]any{
					"protocol": "responses",
					"baseURL":  "https://proxy.example.com",
					"apiKey":   "sk-workspace-key",
				},
			},
		},
	}, "")
	if err != nil {
		t.Fatalf("workspace override: %v", err)
	}
	wsView, err := store.WebConfig(workspace)
	if err != nil || len(wsView.InheritedProfiles) != 1 || wsView.InheritedProfiles[0] != "chat" {
		t.Fatalf("workspace view = %#v, err=%v", wsView, err)
	}
	cfg, configured, err = store.EffectiveWebConfig(workspace)
	if err != nil || !configured || cfg.Models.Providers["deepseek"].APIKey != "sk-workspace-key" {
		t.Fatalf("workspace EffectiveWebConfig = (%#v, %v, %v)", cfg.Models.Providers["deepseek"], configured, err)
	}
	if err := store.ResetWebWorkspaceConfig(workspace, testConfigRevision(t, store, workspace)); err != nil {
		t.Fatal(err)
	}
	cfg, configured, err = store.EffectiveWebConfig(workspace)
	if err != nil || !configured || cfg.Models.Providers["deepseek"].APIKey != "sk-test-secret" {
		t.Fatalf("post-reset EffectiveWebConfig = %q, err=%v", cfg.Models.Providers["deepseek"].APIKey, err)
	}

	// Explicit empty string clears key; apiKeyEnv resolves from environment.
	t.Setenv("TEST_LUNE_KEY", "sk-from-env")
	err = store.SaveWebConfig("", testConfigRevision(t, store, ""), map[string]any{
		"models": map[string]any{
			"providers": map[string]any{
				"deepseek": map[string]any{
					"protocol":  "responses",
					"baseURL":   "https://api.deepseek.com",
					"apiKeyEnv": "TEST_LUNE_KEY",
				},
			},
			"profiles": map[string]any{
				"chat": map[string]any{"provider": "deepseek", "model": "deepseek-chat"},
			},
			"defaultProfile": "chat",
		},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, err = store.EffectiveWebConfig("")
	if err != nil || cfg.Models.Providers["deepseek"].APIKey != "sk-from-env" {
		t.Fatalf("env key = %q, err=%v", cfg.Models.Providers["deepseek"].APIKey, err)
	}
}

func TestWebConfigProviderOriginChangeRequiresCredentialChoice(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	document := func(baseURL string, apiKey ...string) map[string]any {
		provider := map[string]any{"protocol": "responses", "baseURL": baseURL}
		if len(apiKey) > 0 {
			provider["apiKey"] = apiKey[0]
		}
		return map[string]any{"models": map[string]any{
			"providers":      map[string]any{"test": provider},
			"profiles":       map[string]any{"chat": map[string]any{"provider": "test", "model": "test-model"}},
			"defaultProfile": "chat",
		}}
	}
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), document("https://api.example.test/v1", "saved-key"), ""); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), document("https://api.example.test/v2"), ""); err != nil {
		t.Fatalf("path change on same origin should preserve key: %v", err)
	}
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), document("https://other.example.test/v1"), ""); err == nil || err.Error() != providerOriginCredentialError {
		t.Fatalf("changed-origin save error = %v", err)
	}
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), document("https://other.example.test/v1", ""), ""); err != nil {
		t.Fatalf("explicit key clear should allow origin change: %v", err)
	}
	view, err := store.WebConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.SavedKeys) != 0 {
		t.Fatalf("explicit clear left a saved key: %#v", view.SavedKeys)
	}
	cfg, _, err := store.EffectiveWebConfig("")
	if err != nil || cfg.Models.Providers["test"].APIKey != "" {
		t.Fatalf("cleared API key = %q, err=%v", cfg.Models.Providers["test"].APIKey, err)
	}
	const oldEnv, newEnv = "LUNE_CONFIG_OLD_PROVIDER_KEY", "LUNE_CONFIG_NEW_PROVIDER_KEY"
	t.Setenv(oldEnv, "old-env-key")
	t.Setenv(newEnv, "new-env-key")
	envDocument := func(baseURL, envName string, apiKey ...string) map[string]any {
		provider := map[string]any{"protocol": "responses", "baseURL": baseURL, "apiKeyEnv": envName}
		if len(apiKey) > 0 {
			provider["apiKey"] = apiKey[0]
		}
		return map[string]any{"models": map[string]any{
			"providers":      map[string]any{"test": provider},
			"profiles":       map[string]any{"chat": map[string]any{"provider": "test", "model": "test-model"}},
			"defaultProfile": "chat",
		}}
	}
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), envDocument("https://other.example.test/v1", oldEnv), ""); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), envDocument("https://third.example.test/v1", oldEnv, "ignored-key"), ""); err == nil || err.Error() != providerOriginCredentialError {
		t.Fatalf("same-environment origin change error = %v", err)
	}
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), envDocument("https://third.example.test/v1", newEnv), ""); err != nil {
		t.Fatalf("new environment variable should permit origin change: %v", err)
	}
	cfg, _, err = store.EffectiveWebConfig("")
	if err != nil || cfg.Models.Providers["test"].APIKey != "new-env-key" {
		t.Fatalf("new environment credential = %q, err=%v", cfg.Models.Providers["test"].APIKey, err)
	}
}

func TestWebConfigMissingServerCredentialCanBeReplacedInUI(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const envName = "LUNE_TEST_MISSING_PROVIDER_KEY"
	t.Setenv(envName, "")
	document := func(provider map[string]any) map[string]any {
		return map[string]any{"models": map[string]any{
			"providers":      map[string]any{"test": provider},
			"profiles":       map[string]any{"chat": map[string]any{"provider": "test", "model": "test-model"}},
			"defaultProfile": "chat",
		}}
	}

	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), document(map[string]any{
		"protocol": "responses", "baseURL": "https://api.example.test/v1", "apiKeyEnv": envName,
	}), ""); err != nil {
		t.Fatalf("saving a legacy environment credential with a missing variable = %v", err)
	}
	view, err := store.WebConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.AvailableCredentials) != 0 {
		t.Fatalf("missing server credential reported available: %#v", view.AvailableCredentials)
	}
	if len(view.SavedKeys) != 0 {
		t.Fatalf("legacy environment credential reported as a saved database key: %#v", view.SavedKeys)
	}
	if _, _, err := store.EffectiveWebConfig(""); err != nil {
		t.Fatalf("missing environment credential should not block settings load: %v", err)
	}

	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), document(map[string]any{
		"protocol": "responses", "baseURL": "https://api.example.test/v1", "apiKey": "entered-in-ui",
	}), ""); err != nil {
		t.Fatalf("replacing missing server credential with an API key = %v", err)
	}
	config, _, err := store.EffectiveWebConfig("")
	if err != nil || config.Models.Providers["test"].APIKey != "entered-in-ui" {
		t.Fatalf("replacement API key = %q, err=%v", config.Models.Providers["test"].APIKey, err)
	}
	view, err = store.WebConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.AvailableCredentials) != 1 || view.AvailableCredentials[0] != "test" {
		t.Fatalf("replacement credential availability = %#v", view.AvailableCredentials)
	}
}

func TestWebImportAndConnectionsPersistence(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	imp, err := store.PrepareWebImport(`{
		"models": {
			"providers": {
				"openai": {"protocol": "responses", "baseURL": "https://api.openai.com/v1", "apiKey": "sk-imported"}
			},
			"profiles": {
				"gpt5": {"provider": "openai", "model": "gpt-5"}
			},
			"defaultProfile": "gpt5"
		},
		"mcpServers": {"engram": {"transport": "stdio", "command": "engram"}}
	}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(imp.SuppliedKeys) != 1 || imp.SuppliedKeys[0] != "openai" || !imp.HasMCP {
		t.Fatalf("unexpected import preview: %#v", imp)
	}
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), imp.Document, imp.ID); err != nil {
		t.Fatal(err)
	}
	cfg, configured, err := store.EffectiveWebConfig("")
	importedMCP, mcpErr := bootstrap.MCPServersFromProject(cfg.ProjectConfig)
	if err != nil || mcpErr != nil || !configured || cfg.Models.Providers["openai"].APIKey != "sk-imported" || importedMCP["engram"].Command != "engram" {
		t.Fatalf("imported EffectiveWebConfig failed: %#v, %v, %v, mcp=%#v, mcpErr=%v", cfg, configured, err, importedMCP, mcpErr)
	}

	// Remote connections + token persistence + session memory.
	tok := "remote-bearer-token"
	if err := store.SaveWebConnection("remote", "wss://core.example.com:18092/v1/runtime", "Prod Core", &tok, true); err != nil {
		t.Fatal(err)
	}
	if err := store.RememberWebSession("remote", "wss://core.example.com:18092/v1/runtime", "sess-123"); err != nil {
		t.Fatal(err)
	}
	conns, err := store.WebConnections()
	if err != nil || len(conns) != 1 || !conns[0].Remembered || conns[0].Session != "sess-123" {
		t.Fatalf("WebConnections = %#v, err=%v", conns, err)
	}
	gotToken, err := store.WebRemoteToken("wss://core.example.com:18092/v1/runtime")
	if err != nil || gotToken != tok {
		t.Fatalf("WebRemoteToken = %q, err=%v", gotToken, err)
	}
	if err := store.DeleteWebConnection("remote", "wss://core.example.com:18092/v1/runtime"); err != nil {
		t.Fatal(err)
	}
	if gotAfter, err := store.WebRemoteToken("wss://core.example.com:18092/v1/runtime"); err != nil || gotAfter != "" {
		t.Fatalf("token not deleted: %q, %v", gotAfter, err)
	}
}

func TestFetchWebProviderModels(t *testing.T) {
	openaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer sk-openai-test" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"},{"id":"deepseek-chat","display_name":"DeepSeek Chat"}]}`))
	}))
	defer openaiSrv.Close()

	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("x-api-key") != "sk-anth-test" || r.Header.Get("anthropic-version") == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-3-7-sonnet-20250219","display_name":"Claude 3.7 Sonnet"}]}`))
	}))
	defer anthSrv.Close()

	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), map[string]any{
		"models": map[string]any{
			"providers": map[string]any{
				"openai": map[string]any{"protocol": "responses", "baseURL": openaiSrv.URL, "apiKey": "sk-openai-test"},
				"anth":   map[string]any{"protocol": "anthropic-messages", "baseURL": anthSrv.URL, "apiKey": "sk-anth-test"},
			},
			"profiles": map[string]any{},
		},
	}, ""); err != nil {
		t.Fatal(err)
	}

	models, err := store.FetchWebProviderModels(t.Context(), "", "openai")
	if err != nil || len(models) != 2 || models[0].ID != "deepseek-chat" || models[1].ID != "gpt-5" {
		t.Fatalf("openai models = (%#v, %v)", models, err)
	}
	anthModels, err := store.FetchWebProviderModels(t.Context(), "", "anth")
	if err != nil || len(anthModels) != 1 || anthModels[0].DisplayName != "Claude 3.7 Sonnet" {
		t.Fatalf("anthropic models = (%#v, %v)", anthModels, err)
	}
}

func TestWebConfigMCPRedactionAndEnvMerge(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Save global MCP servers before configuring any model providers.
	err = store.SaveWebConfig("", testConfigRevision(t, store, ""), map[string]any{
		"mcpServers": map[string]any{
			"local": map[string]any{
				"transport":     "stdio",
				"command":       "npx",
				"args":          []string{"-y", "@modelcontextprotocol/server-filesystem", "."},
				"inheritEnv":    []string{"HOME", "WORK_API_TOKEN"},
				"toolOverrides": map[string]any{"web_search": "search"},
				"env": map[string]any{
					"API_TOKEN": "s3cr3t-value",
					"MODE":      "prod",
				},
			},
			"docs": map[string]any{
				"transport": "streamable-http",
				"url":       "https://mcp.example.com/mcp",
			},
		},
	}, "")
	if err != nil {
		t.Fatalf("SaveWebConfig MCP initial: %v", err)
	}

	view, err := store.WebConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if !view.HasMCP || len(view.MCPServers) != 2 {
		t.Fatalf("WebConfig MCP = (hasMCP=%v, servers=%#v)", view.HasMCP, view.MCPServers)
	}
	localSummary := view.MCPServers["local"]
	if localSummary.Transport != "stdio" || localSummary.Command != "npx" ||
		len(localSummary.EnvKeys) != 2 || localSummary.EnvKeys[0] != "API_TOKEN" || localSummary.EnvKeys[1] != "MODE" {
		t.Fatalf("unexpected local summary: %#v", localSummary)
	}
	if len(localSummary.InheritEnv) != 2 || localSummary.InheritEnv[0] != "HOME" || localSummary.InheritEnv[1] != "WORK_API_TOKEN" {
		t.Fatalf("unexpected inherited environment summary: %#v", localSummary.InheritEnv)
	}
	if localSummary.ToolOverrides["web_search"] != "search" {
		t.Fatalf("unexpected tool override summary: %#v", localSummary.ToolOverrides)
	}
	rawView, _ := json.Marshal(view)
	if contains := string(rawView); contains == "" || jsonStringContains(contains, "s3cr3t-value") {
		t.Fatalf("WebConfig leaked MCP env secret value: %s", contains)
	}

	// Update keeping API_TOKEN via keepEnvKeys, adding NEW_VAR, and dropping MODE.
	err = store.SaveWebConfig("", testConfigRevision(t, store, ""), map[string]any{
		"mcpServers": map[string]any{
			"local": map[string]any{
				"transport":     "stdio",
				"command":       "npx",
				"args":          []string{"-y", "@modelcontextprotocol/server-filesystem", "."},
				"inheritEnv":    []string{"HOME", "WORK_API_TOKEN"},
				"toolOverrides": map[string]any{"web_search": "search"},
				"keepEnvKeys":   []string{"API_TOKEN"},
				"env": map[string]any{
					"NEW_VAR": "1",
				},
			},
			"docs": map[string]any{
				"transport": "streamable-http",
				"url":       "https://mcp.example.com/mcp",
			},
		},
	}, "")
	if err != nil {
		t.Fatalf("SaveWebConfig MCP merge: %v", err)
	}
	cfg, _, err := store.EffectiveWebConfig("")
	if err != nil {
		t.Fatalf("EffectiveWebConfig after MCP merge: %v", err)
	}
	mcpServers, err := bootstrap.MCPServersFromProject(cfg.ProjectConfig)
	if err != nil {
		t.Fatalf("MCPServersFromProject: %v", err)
	}
	gotEnv := mcpServers["local"].Env
	if gotEnv["API_TOKEN"] != "s3cr3t-value" || gotEnv["NEW_VAR"] != "1" || len(gotEnv) != 2 {
		t.Fatalf("merged MCP env = %#v, want API_TOKEN + NEW_VAR only", gotEnv)
	}
	if got := mcpServers["local"].InheritEnv; len(got) != 2 || got[0] != "HOME" || got[1] != "WORK_API_TOKEN" {
		t.Fatalf("merged MCP inheritEnv = %#v, want preserved selected names", got)
	}
	if got := mcpServers["local"].ToolOverrides["web_search"]; got != "search" {
		t.Fatalf("merged MCP tool override = %q, want search", got)
	}

	// Saving models without mcpServers preserves existing MCP configuration.
	err = store.SaveWebConfig("", testConfigRevision(t, store, ""), map[string]any{
		"models": map[string]any{
			"providers": map[string]any{
				"openai": map[string]any{"protocol": "responses", "baseURL": "https://api.openai.com/v1", "apiKey": "sk-1"},
			},
			"profiles":       map[string]any{"chat": map[string]any{"provider": "openai", "model": "gpt-5"}},
			"defaultProfile": "chat",
		},
	}, "")
	if err != nil {
		t.Fatalf("SaveWebConfig models without mcpServers: %v", err)
	}
	cfg, configured, err := store.EffectiveWebConfig("")
	mcpServers, mcpErr := bootstrap.MCPServersFromProject(cfg.ProjectConfig)
	if err != nil || mcpErr != nil || !configured || len(mcpServers) != 2 {
		t.Fatalf("EffectiveWebConfig lost MCP servers: configured=%v err=%v mcpErr=%v mcp=%#v", configured, err, mcpErr, mcpServers)
	}

	// Clearing mcpServers removes all entries.
	err = store.SaveWebConfig("", testConfigRevision(t, store, ""), map[string]any{"mcpServers": map[string]any{}}, "")
	if err != nil {
		t.Fatalf("SaveWebConfig clear MCP: %v", err)
	}
	clearedView, err := store.WebConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if clearedView.HasMCP || len(clearedView.MCPServers) != 0 {
		t.Fatalf("expected cleared MCP view, got %#v", clearedView)
	}
}

func jsonStringContains(haystack, needle string) bool {
	return len(needle) > 0 && len(haystack) >= len(needle) && func() bool {
		for i := 0; i <= len(haystack)-len(needle); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	}()
}

func TestWebMediaSettingsRoundTrip(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	err = store.SaveWebConfig("", testConfigRevision(t, store, ""), map[string]any{"models": map[string]any{
		"providers":      map[string]any{"native": map[string]any{"protocol": "gemini-native", "baseURL": "https://example.test/v1beta"}},
		"profiles":       map[string]any{"main": map[string]any{"provider": "native", "model": "m", "supportsInputAudio": true, "supportsInputVideo": true}},
		"defaultProfile": "main",
	}}, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg, ok, err := store.EffectiveWebConfig(t.TempDir())
	if err != nil || !ok {
		t.Fatalf("read settings: %v", err)
	}
	profile := cfg.Models.Profiles["main"]
	if !profile.SupportsInputAudio || !profile.SupportsInputVideo || cfg.Models.Providers["native"].Protocol != "gemini-native" {
		t.Fatal("media profile lost")
	}
}

func TestConfigCipherBindsSecretsToScope(t *testing.T) {
	if SecretsProtected() {
		t.Skip("Windows uses DPAPI")
	}
	path := filepath.Join(t.TempDir(), "settings.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	text := rand.Text()
	tx, err := store.beginConfig()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.close()
	enc, data, err := tx.encodeWebSecret("scope", "one", text)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(text)) {
		t.Fatal("secret in plaintext")
	}
	for _, name := range []string{"one", "two"} {
		if _, err := tx.Exec("INSERT INTO web_secrets(scope,name,encoding,value,updated_at) VALUES(?,?,?,?,0)", "scope", name, enc, data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	next, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	tx, err = next.beginConfig()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.close()
	if v, ok, err := tx.readWebSecret("scope", "one"); err != nil || !ok || v != text {
		t.Fatal("failed to restore credential")
	}
	if _, _, err := tx.readWebSecret("scope", "two"); err == nil {
		t.Fatal("accepted another credential's ciphertext")
	}
	if err := os.Rename(store.modelAccountDir, store.modelAccountDir+"-unavailable"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := tx.encodeWebSecret("scope", "one", text); err == nil {
		t.Fatal("missing key silently replaced")
	}
}

func TestSharedConfigReadsOneSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.db")
	reader, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	writer, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	save := func(url, key string) {
		doc := map[string]any{"models": map[string]any{"providers": map[string]any{"model": map[string]any{"baseURL": url, "protocol": "responses", "apiKey": key}}}}
		if err := writer.SaveWebConfig("", testConfigRevision(t, writer, ""), doc, ""); err != nil {
			t.Fatal(err)
		}
	}
	first, second := rand.Text(), rand.Text()
	save("https://first.example", first)
	tx, err := reader.beginConfig()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.close()
	doc, err := tx.webDocument("")
	if err != nil {
		t.Fatal(err)
	}
	save("https://second.example", second)
	resolved, err := tx.resolvedWebConfigMap("", doc, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := parseWebCatalog(resolved)
	if err != nil || cat.providers["model"]["apiKey"] != first || cat.providers["model"]["baseURL"] != "https://first.example" {
		t.Fatal("combined different versions of the provider")
	}
	tx.close()
	_, url, key, _, err := reader.resolveProviderForFetch("", "model")
	if err != nil || key != second || url != "https://second.example" {
		t.Fatal("new read did not observe updated provider", err)
	}
}

func TestConcurrentConfigPreviews(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	preview := func(key string) WebConfigImport {
		imp, err := store.PrepareWebImport(`{"models":{"providers":{"model":{"protocol":"responses","baseURL":"https://first.example","apiKey":"` + key + `"}}}}`)
		if err != nil {
			t.Fatal(err)
		}
		return imp
	}
	first, second := rand.Text(), rand.Text()
	a, b := preview(first), preview(second)
	provider := a.Document["models"].(map[string]any)["providers"].(map[string]any)["model"].(map[string]any)
	provider["baseURL"] = "https://second.example"
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), a.Document, a.ID); err == nil {
		t.Fatal("imported secret allowed at changed origin")
	}
	provider["baseURL"] = "https://first.example"
	for _, item := range []struct {
		preview WebConfigImport
		key     string
	}{{a, first}, {b, second}} {
		if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), item.preview.Document, item.preview.ID); err != nil {
			t.Fatal(err)
		}
		_, _, key, _, err := store.resolveProviderForFetch("", "model")
		if err != nil || key != item.key {
			t.Fatal("mixed credentials from different previews", err)
		}
		if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), item.preview.Document, item.preview.ID); err == nil {
			t.Fatal("accepted consumed preview")
		}
	}
}

func testConfigRevision(t *testing.T, store *Store, scope string) string {
	t.Helper()
	v, err := store.WebConfig(scope)
	if err != nil {
		t.Fatal(err)
	}
	return v.Revision
}

func TestConfigRevisionProtectsAcrossHosts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	first, err := OpenUser()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := OpenUser()
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	workspace := t.TempDir()
	global := testConfigRevision(t, first, "")
	prior := testConfigRevision(t, first, workspace)
	config := map[string]any{"runtime": map[string]any{"maxParallelAgents": 2}}
	if err = second.SaveWebConfig("", global, config, ""); err != nil {
		t.Fatal(err)
	}
	if err = first.SaveWebConfig("", global, map[string]any{}, ""); !errors.Is(err, ErrConfigConflict) {
		t.Fatal("stale global settings", err)
	}
	if err = first.SaveWebConfig(workspace, prior, config, ""); !errors.Is(err, ErrConfigConflict) {
		t.Fatal("stale inherited settings", err)
	}
	rev := testConfigRevision(t, first, workspace)
	if err = second.SaveWebConfig(workspace, rev, config, ""); err != nil {
		t.Fatal(err)
	}
	if err = first.ResetWebWorkspaceConfig(workspace, rev); !errors.Is(err, ErrConfigConflict) {
		t.Fatal("stale reset", err)
	}
	if err = first.ResetWebWorkspaceConfig(workspace, testConfigRevision(t, first, workspace)); err != nil {
		t.Fatal(err)
	}
}
