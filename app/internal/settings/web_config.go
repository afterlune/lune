package settings

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/afterlune/lune/app/extensions/mcp"
	workflowplan "github.com/afterlune/lune/app/extensions/workflow/plan"
	"github.com/afterlune/lune/app/internal/bootstrap"
	core "github.com/afterlune/lune/app/internal/host"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/tools"
)

const WebStartupConfigLimit = 1024 * 1024

var ErrInvalidRemoteURL = errors.New("use a wss:// Core URL without credentials, query, or fragment")

type MCPServerSummary struct {
	Transport         string            `json:"transport"`
	Command           string            `json:"command,omitempty"`
	Args              []string          `json:"args,omitempty"`
	EnvKeys           []string          `json:"envKeys,omitempty"`
	InheritEnv        []string          `json:"inheritEnv,omitempty"`
	ToolOverrides     map[string]string `json:"toolOverrides,omitempty"`
	URL               string            `json:"url,omitempty"`
	ClientMetadataURL string            `json:"clientMetadataURL,omitempty"`
}

type WebConfigView struct {
	Revision             string                      `json:"revision"`
	Document             map[string]any              `json:"document"`
	SavedKeys            []string                    `json:"savedKeys"`
	AvailableCredentials []string                    `json:"availableCredentials"`
	HasMCP               bool                        `json:"hasMCP"`
	MCPServers           map[string]MCPServerSummary `json:"mcpServers,omitempty"`
	CanSaveSecrets       bool                        `json:"canSaveSecrets"`
	SecretStorage        string                      `json:"secretStorage"`
	InheritedProfiles    []string                    `json:"inheritedProfiles"`
}

type configDraft struct {
	document map[string]any
	created  time.Time
	expiry   *time.Timer
}

type WebConfigImport struct {
	ID             string         `json:"id"`
	Document       map[string]any `json:"document"`
	SuppliedKeys   []string       `json:"suppliedKeys"`
	UnresolvedKeys []string       `json:"unresolvedKeys"`
	HasMCP         bool           `json:"hasMCP"`
}

type WebConnection struct {
	Mode       string `json:"mode"`
	Address    string `json:"address"`
	Name       string `json:"name"`
	Remembered bool   `json:"remembered"`
	Session    string `json:"session,omitempty"`
}

type webCatalog struct {
	models    map[string]any
	providers map[string]map[string]any
	profiles  map[string]map[string]any
}

type webSecretValue struct {
	set      bool
	text     string
	encoding string
	stored   []byte
}

func normalizeWebScope(scope string) (string, error) {
	trimmed := strings.TrimSpace(scope)
	if trimmed == "" {
		return "", nil
	}
	return workspaceConfigKey(trimmed)
}

func NormalizeRemoteURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "wss" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", ErrInvalidRemoteURL
	}
	return parsed.String(), nil
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return map[string]any{}
	}
	data, err := json.Marshal(src)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

func checkAllowedFields(obj map[string]any, allowed []string, section string) error {
	for key := range obj {
		if key == "__proto__" || key == "constructor" || key == "prototype" {
			return errors.New("configuration contains a reserved field name")
		}
		matched := false
		for _, field := range allowed {
			if key == field {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("use the supported, case-sensitive fields in %s (%s)", section, key)
		}
	}
	return nil
}

func asJSONMap(value any) (map[string]any, error) {
	if value == nil {
		return map[string]any{}, nil
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("configuration section must be a JSON object")
	}
	return obj, nil
}

func parseWebCatalog(document map[string]any) (webCatalog, error) {
	if err := checkAllowedFields(document, []string{"models", "runtime", "attachments", "mcpServers", "extensions"}, "the configuration"); err != nil {
		return webCatalog{}, err
	}
	modelsMap, err := asJSONMap(document["models"])
	if err != nil {
		return webCatalog{}, err
	}
	if err := checkAllowedFields(modelsMap, []string{"providers", "profiles", "defaultProfile"}, "models"); err != nil {
		return webCatalog{}, err
	}
	providersRaw, err := asJSONMap(modelsMap["providers"])
	if err != nil {
		return webCatalog{}, err
	}
	providers := make(map[string]map[string]any, len(providersRaw))
	for name, entry := range providersRaw {
		item, err := asJSONMap(entry)
		if err != nil {
			return webCatalog{}, err
		}
		if err := checkAllowedFields(item, []string{"protocol", "baseURL", "apiKey", "apiKeyEnv", "apiKeyKeyringRef", "serverCompaction"}, "a provider"); err != nil {
			return webCatalog{}, err
		}
		providers[name] = item
	}
	profilesRaw, err := asJSONMap(modelsMap["profiles"])
	if err != nil {
		return webCatalog{}, err
	}
	profiles := make(map[string]map[string]any, len(profilesRaw))
	for name, entry := range profilesRaw {
		item, err := asJSONMap(entry)
		if err != nil {
			return webCatalog{}, err
		}
		if err := checkAllowedFields(item, []string{"provider", "model", "displayName", "contextWindow", "maxOutputTokens", "supportsInputImages", "supportsInputAudio", "supportsInputVideo"}, "a model profile"); err != nil {
			return webCatalog{}, err
		}
		profiles[name] = item
	}
	return webCatalog{models: modelsMap, providers: providers, profiles: profiles}, nil
}

func withProvidersAndProfiles(document map[string]any, cat webCatalog, providers map[string]map[string]any) map[string]any {
	out := cloneMap(document)
	if len(cat.models) == 0 && len(providers) == 0 && len(cat.profiles) == 0 {
		return out
	}
	models := cloneMap(cat.models)
	if len(providers) > 0 {
		providersCopy := make(map[string]any, len(providers))
		for k, v := range providers {
			providersCopy[k] = cloneMap(v)
		}
		models["providers"] = providersCopy
	} else {
		delete(models, "providers")
	}
	if len(cat.profiles) > 0 {
		profilesCopy := make(map[string]any, len(cat.profiles))
		for k, v := range cat.profiles {
			profilesCopy[k] = cloneMap(v)
		}
		models["profiles"] = profilesCopy
	}
	out["models"] = models
	return out
}

func mergeConfigMaps(globalDoc, localDoc map[string]any) (map[string]any, error) {
	inherited, err := parseWebCatalog(globalDoc)
	if err != nil {
		return nil, err
	}
	overrides, err := parseWebCatalog(localDoc)
	if err != nil {
		return nil, err
	}
	mergedProviders := make(map[string]any, len(inherited.providers)+len(overrides.providers))
	for k, v := range inherited.providers {
		mergedProviders[k] = cloneMap(v)
	}
	for k, v := range overrides.providers {
		mergedProviders[k] = cloneMap(v)
	}
	mergedProfiles := make(map[string]any, len(inherited.profiles)+len(overrides.profiles))
	for k, v := range inherited.profiles {
		mergedProfiles[k] = cloneMap(v)
	}
	for k, v := range overrides.profiles {
		mergedProfiles[k] = cloneMap(v)
	}
	mergedModels := cloneMap(inherited.models)
	for k, v := range overrides.models {
		mergedModels[k] = v
	}
	if len(mergedProviders) > 0 {
		mergedModels["providers"] = mergedProviders
	}
	if len(mergedProfiles) > 0 {
		mergedModels["profiles"] = mergedProfiles
	}
	mergedRuntime := cloneMap(globalDoc)
	runtimeGlobal, _ := asJSONMap(mergedRuntime["runtime"])
	runtimeLocal, _ := asJSONMap(localDoc["runtime"])
	mergedRuntimeObj := cloneMap(runtimeGlobal)
	for k, v := range runtimeLocal {
		mergedRuntimeObj[k] = v
	}
	attachGlobal, _ := asJSONMap(globalDoc["attachments"])
	attachLocal, _ := asJSONMap(localDoc["attachments"])
	mergedAttach := cloneMap(attachGlobal)
	for k, v := range attachLocal {
		mergedAttach[k] = v
	}
	mcpGlobal, _ := asJSONMap(globalDoc["mcpServers"])
	mcpLocal, _ := asJSONMap(localDoc["mcpServers"])
	mergedMCP := cloneMap(mcpGlobal)
	for k, v := range mcpLocal {
		mergedMCP[k] = v
	}

	out := cloneMap(globalDoc)
	for k, v := range localDoc {
		out[k] = v
	}
	if len(mergedModels) > 0 {
		out["models"] = mergedModels
	}
	if len(mergedRuntimeObj) > 0 {
		out["runtime"] = mergedRuntimeObj
	}
	if len(mergedAttach) > 0 {
		out["attachments"] = mergedAttach
	}
	if len(mergedMCP) > 0 {
		out["mcpServers"] = mergedMCP
	}
	return out, nil
}

func (tx *configTx) webDocument(scope string) (map[string]any, error) {
	var encoded string
	err := tx.QueryRow(`SELECT document FROM web_configs WHERE scope = ?`, scope).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read web configuration: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(encoded), &doc); err != nil || doc == nil {
		return nil, fmt.Errorf("decode web configuration: %w", err)
	}
	return doc, nil
}

func (tx *configTx) hasWebSecret(scope, name string) (bool, error) {
	var one int
	err := tx.QueryRow(`SELECT 1 FROM web_secrets WHERE scope = ? AND name = ?`, scope, name).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (tx *configTx) readWebSecret(scope, name string) (string, bool, error) {
	var encoding string
	var value []byte
	err := tx.QueryRow(`SELECT encoding, value FROM web_secrets WHERE scope = ? AND name = ?`, scope, name).Scan(&encoding, &value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read web secret: %w", err)
	}
	if encoding == "dpapi" {
		plain, decErr := UnprotectSecret(value)
		if decErr != nil {
			return "", false, fmt.Errorf("decrypt web secret: %w", decErr)
		}
		return plain, true, nil
	}
	if encoding != "gcm" {
		return "", false, errors.New("unrecognized credential encoding")
	}
	aead, err := tx.configCipher(false)
	if err != nil {
		return "", false, err
	}
	data, err := aead.Open(nil, nil, value, []byte(scope+"\x00"+name))
	if err != nil {
		return "", false, errors.New("cannot unlock saved credential")
	}
	return string(data), true, nil
}

var ErrConfigConflict = errors.New("configuration changed in another client; reopen settings before saving")

// Workspace edits also depend on inherited providers. Compare both stamps
// inside the same SQLite transaction that reads or updates the document.
func configRevision(tx *sql.Tx, scope string) (string, error) {
	var global, local int64
	err := tx.QueryRow(`SELECT
        COALESCE((SELECT updated_at FROM web_configs WHERE scope=''),0),
        COALESCE((SELECT updated_at FROM web_configs WHERE scope=?),0)`, scope).Scan(&global, &local)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%d:%s", global, local, scope), nil
}

func checkConfigRevision(tx *sql.Tx, scope, want string) error {
	current, err := configRevision(tx, scope)
	if err != nil {
		return err
	}
	if current != want {
		return ErrConfigConflict
	}
	return nil
}

func (s *Store) WebConfig(scope string) (WebConfigView, error) {
	normalized, err := normalizeWebScope(scope)
	if err != nil {
		return WebConfigView{}, err
	}
	tx, err := s.beginConfig()
	if err != nil {
		return WebConfigView{}, err
	}
	defer tx.close()
	doc, err := tx.webDocument(normalized)
	if err != nil {
		return WebConfigView{}, err
	}
	cat, err := parseWebCatalog(doc)
	if err != nil {
		return WebConfigView{}, err
	}
	savedKeys := make([]string, 0, len(cat.providers))
	availableCredentials := make([]string, 0, len(cat.providers))
	for name := range cat.providers {
		if envName, _ := cat.providers[name]["apiKeyEnv"].(string); envName != "" {
			if strings.TrimSpace(os.Getenv(envName)) != "" {
				availableCredentials = append(availableCredentials, name)
			}
			continue
		}
		ok, err := tx.hasWebSecret(normalized, "provider:"+name)
		if err != nil {
			return WebConfigView{}, err
		}
		if ok {
			savedKeys = append(savedKeys, name)
			availableCredentials = append(availableCredentials, name)
		}
	}
	sort.Strings(savedKeys)
	sort.Strings(availableCredentials)
	mcpJSON, hasMCP, err := tx.readWebSecret(normalized, "mcp")
	if err != nil {
		return WebConfigView{}, err
	}
	var mcpSummaries map[string]MCPServerSummary
	if hasMCP && strings.TrimSpace(mcpJSON) != "" {
		mcpSummaries = summarizeMCPServers(mcpJSON)
	}
	inheritedProfiles := []string{}
	if normalized != "" {
		globalDoc, err := tx.webDocument("")
		if err != nil {
			return WebConfigView{}, err
		}
		globalCat, err := parseWebCatalog(globalDoc)
		if err != nil {
			return WebConfigView{}, err
		}
		for name := range globalCat.profiles {
			inheritedProfiles = append(inheritedProfiles, name)
		}
		sort.Strings(inheritedProfiles)
	}
	storage := "encrypted"
	revision, err := configRevision(tx.Tx, normalized)
	if err != nil {
		return WebConfigView{}, err
	}
	return WebConfigView{
		Revision:             revision,
		Document:             doc,
		SavedKeys:            savedKeys,
		AvailableCredentials: availableCredentials,
		HasMCP:               hasMCP,
		MCPServers:           mcpSummaries,
		CanSaveSecrets:       true,
		SecretStorage:        storage,
		InheritedProfiles:    inheritedProfiles,
	}, nil
}

func summarizeMCPServers(rawJSON string) map[string]MCPServerSummary {
	var parsed map[string]map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil || len(parsed) == 0 {
		return nil
	}
	out := make(map[string]MCPServerSummary, len(parsed))
	for name, entry := range parsed {
		transport, _ := entry["transport"].(string)
		summary := MCPServerSummary{Transport: transport}
		if cmd, ok := entry["command"].(string); ok && cmd != "" {
			summary.Command = cmd
		}
		if rawArgs, ok := entry["args"].([]any); ok && len(rawArgs) > 0 {
			args := make([]string, 0, len(rawArgs))
			for _, a := range rawArgs {
				if s, ok := a.(string); ok {
					args = append(args, s)
				}
			}
			if len(args) > 0 {
				summary.Args = args
			}
		}
		if rawEnv, ok := entry["env"].(map[string]any); ok && len(rawEnv) > 0 {
			keys := make([]string, 0, len(rawEnv))
			for k := range rawEnv {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			summary.EnvKeys = keys
		}
		if rawInherited, ok := entry["inheritEnv"].([]any); ok {
			for _, value := range rawInherited {
				if name, ok := value.(string); ok {
					summary.InheritEnv = append(summary.InheritEnv, name)
				}
			}
		}
		if rawOverrides, ok := entry["toolOverrides"].(map[string]any); ok {
			overrides := make(map[string]string, len(rawOverrides))
			for toolName, remoteName := range rawOverrides {
				if remoteName, ok := remoteName.(string); ok {
					overrides[toolName] = remoteName
				}
			}
			if len(overrides) > 0 {
				summary.ToolOverrides = overrides
			}
		}
		if u, ok := entry["url"].(string); ok && u != "" {
			summary.URL = u
		}
		if cm, ok := entry["clientMetadataURL"].(string); ok && cm != "" {
			summary.ClientMetadataURL = cm
		}
		out[name] = summary
	}
	return out
}

func mergeIncomingMCPServers(incoming map[string]any, existingJSON string) (map[string]any, error) {
	if err := checkAllowedFields(incoming, func() []string {
		keys := make([]string, 0, len(incoming))
		for k := range incoming {
			keys = append(keys, k)
		}
		return keys
	}(), "mcpServers"); err != nil {
		return nil, err
	}
	var oldServers map[string]map[string]any
	if strings.TrimSpace(existingJSON) != "" {
		_ = json.Unmarshal([]byte(existingJSON), &oldServers)
	}
	out := make(map[string]any, len(incoming))
	for name, rawEntry := range incoming {
		entry, err := asJSONMap(rawEntry)
		if err != nil {
			return nil, err
		}
		if err := checkAllowedFields(entry, []string{"transport", "command", "args", "env", "inheritEnv", "keepEnvKeys", "toolOverrides", "url", "clientMetadataURL"}, fmt.Sprintf("mcpServers[%q]", name)); err != nil {
			return nil, err
		}
		clean := cloneMap(entry)
		if rawOverrides, ok := clean["toolOverrides"]; ok {
			overrides, err := asJSONMap(rawOverrides)
			if err != nil {
				return nil, fmt.Errorf("mcpServers[%q].toolOverrides must be an object", name)
			}
			for toolName, remoteName := range overrides {
				if strings.TrimSpace(toolName) == "" {
					return nil, fmt.Errorf("mcpServers[%q].toolOverrides must have non-empty tool names", name)
				}
				if remoteName, ok := remoteName.(string); !ok || strings.TrimSpace(remoteName) == "" {
					return nil, fmt.Errorf("mcpServers[%q].toolOverrides[%q] must be a non-empty string", name, toolName)
				}
			}
			clean["toolOverrides"] = overrides
		}
		rawKeep := clean["keepEnvKeys"]
		delete(clean, "keepEnvKeys")

		mergedEnv := map[string]string{}
		if oldServer, ok := oldServers[name]; ok {
			if oldEnv, ok := oldServer["env"].(map[string]any); ok {
				if keepList, ok := rawKeep.([]any); ok {
					for _, k := range keepList {
						if keyStr, ok := k.(string); ok {
							if val, exists := oldEnv[keyStr].(string); exists {
								mergedEnv[keyStr] = val
							}
						}
					}
				}
			}
		}
		if rawEnv, hasEnv := clean["env"]; hasEnv && rawEnv != nil {
			envMap, err := asJSONMap(rawEnv)
			if err != nil {
				return nil, err
			}
			for k, v := range envMap {
				strVal, ok := v.(string)
				if !ok {
					return nil, fmt.Errorf("mcpServers[%q].env[%q] must be a string", name, k)
				}
				mergedEnv[k] = strVal
			}
		}
		delete(clean, "env")
		if len(mergedEnv) > 0 {
			clean["env"] = mergedEnv
		}
		out[name] = clean
	}
	return out, nil
}

func (s *Store) PrepareWebImport(rawJSON string) (WebConfigImport, error) {
	if len(rawJSON) > WebStartupConfigLimit {
		return WebConfigImport{}, errors.New("configuration file exceeds 1 MiB")
	}
	var doc map[string]any
	decoder := json.NewDecoder(bytes.NewBufferString(rawJSON))
	if err := decoder.Decode(&doc); err != nil || doc == nil {
		return WebConfigImport{}, errors.New("selected file is not a valid JSON object")
	}
	cat, err := parseWebCatalog(doc)
	if err != nil {
		return WebConfigImport{}, err
	}
	supplied := make([]string, 0)
	unresolved := make([]string, 0)
	publicProviders := make(map[string]map[string]any, len(cat.providers))
	for name, entry := range cat.providers {
		clean := cloneMap(entry)
		apiKey, _ := clean["apiKey"].(string)
		keyringRef, _ := clean["apiKeyKeyringRef"].(string)
		apiKeyEnv, _ := clean["apiKeyEnv"].(string)
		delete(clean, "apiKey")
		delete(clean, "apiKeyKeyringRef")
		if keyringRef != "" && apiKey == "" && apiKeyEnv == "" {
			unresolved = append(unresolved, name)
		}
		if apiKey != "" {
			supplied = append(supplied, name)
		}
		publicProviders[name] = clean
	}
	sort.Strings(supplied)
	sort.Strings(unresolved)
	publicDoc := withProvidersAndProfiles(doc, cat, publicProviders)
	_, hasMCP := publicDoc["mcpServers"]
	delete(publicDoc, "mcpServers")

	id := rand.Text()
	s.importMu.Lock()
	// Windows share a service. Bound the number and lifetime of previews
	// containing credentials without invalidating another window on import.
	const maxDrafts = 8
	if s.importDrafts == nil {
		s.importDrafts = make(map[string]configDraft)
	}
	if len(s.importDrafts) >= maxDrafts {
		oldest := ""
		for key, d := range s.importDrafts {
			if oldest == "" || d.created.Before(s.importDrafts[oldest].created) {
				oldest = key
			}
		}
		s.importDrafts[oldest].expiry.Stop()
		delete(s.importDrafts, oldest)
	}
	draft := configDraft{document: doc, created: time.Now()}
	draft.expiry = time.AfterFunc(15*time.Minute, func() {
		s.importMu.Lock()
		delete(s.importDrafts, id)
		s.importMu.Unlock()
	})
	s.importDrafts[id] = draft
	s.importMu.Unlock()

	return WebConfigImport{
		ID:             id,
		Document:       publicDoc,
		SuppliedKeys:   supplied,
		UnresolvedKeys: unresolved,
		HasMCP:         hasMCP,
	}, nil
}

func (tx *configTx) resolvedWebConfigMap(scope string, doc map[string]any, pending map[string]webSecretValue, sources *ModelSources) (map[string]any, error) {
	cat, err := parseWebCatalog(doc)
	if err != nil {
		return nil, err
	}
	layer := "shared"
	if scope != "" {
		layer = "workspace"
	}
	if sources != nil {
		for name := range cat.profiles {
			sources.Profiles[name] = layer
		}
	}
	providers := make(map[string]map[string]any, len(cat.providers))
	readSecret := func(name string) (string, bool, error) {
		if pending != nil {
			if change, ok := pending[name]; ok {
				if !change.set {
					return "", false, nil
				}
				return change.text, true, nil
			}
		}
		return tx.readWebSecret(scope, name)
	}
	for name, provider := range cat.providers {
		item := cloneMap(provider)
		delete(item, "apiKeyKeyringRef")
		if envVal, hasEnv := item["apiKeyEnv"]; hasEnv {
			envName, ok := envVal.(string)
			if !ok || strings.TrimSpace(envName) == "" {
				return nil, fmt.Errorf("provider %q apiKeyEnv must be a non-empty variable name", name)
			}
			delete(item, "apiKeyEnv")
			val := os.Getenv(envName)
			item["apiKey"] = val
		} else {
			key, ok, err := readSecret("provider:" + name)
			if err != nil {
				return nil, err
			}
			if ok {
				item["apiKey"] = key
			} else {
				item["apiKey"] = ""
			}
		}
		if sources != nil {
			env, _ := provider["apiKeyEnv"].(string)
			source := ProviderSource{Scope: layer, Credential: "none", env: env}
			if env != "" {
				source.Credential = "environment"
			} else if item["apiKey"] != "" {
				source.Credential = "settings"
			}
			sources.Providers[name] = source
		}
		providers[name] = item
	}
	out := withProvidersAndProfiles(doc, cat, providers)
	if mcpJSON, ok, err := readSecret("mcp"); err != nil {
		return nil, err
	} else if ok && strings.TrimSpace(mcpJSON) != "" {
		var mcpObj map[string]any
		if err := json.Unmarshal([]byte(mcpJSON), &mcpObj); err != nil {
			return nil, fmt.Errorf("decode saved MCP servers: %w", err)
		}
		out["mcpServers"] = mcpObj
	}
	return out, nil
}

func validateMergedWebProject(merged map[string]any) (core.ProjectConfig, bool, error) {
	normalized := cloneMap(merged)
	extMap := map[string]any{}
	if existingExt, err := asJSONMap(normalized["extensions"]); err == nil {
		extMap = cloneMap(existingExt)
	}
	if rawMCP, hasMCP := normalized["mcpServers"]; hasMCP {
		extMap[mcp.ConfigKey] = rawMCP
		delete(normalized, "mcpServers")
	}
	if rtRaw, ok := normalized["runtime"]; ok {
		if rtMap, err := asJSONMap(rtRaw); err == nil {
			rtCopy := cloneMap(rtMap)
			if maxLines, hasLines := rtCopy["commandOutputMaxLines"]; hasLines {
				codingMap, _ := asJSONMap(extMap[tools.ConfigKey])
				codingMap = cloneMap(codingMap)
				codingMap["commandOutputMaxLines"] = maxLines
				extMap[tools.ConfigKey] = codingMap
				delete(rtCopy, "commandOutputMaxLines")
			}
			if permissions, err := asJSONMap(rtCopy["permissions"]); err == nil {
				if mode, exists := permissions["plan"]; exists {
					planMap, _ := asJSONMap(extMap[workflowplan.ConfigKey])
					planMap = cloneMap(planMap)
					if _, duplicate := planMap["preferredPermissionMode"]; duplicate {
						return core.ProjectConfig{}, false, errors.New("Plan permission preference is configured in both runtime.permissions.plan and extensions.lune.workflow.plan")
					}
					planMap["preferredPermissionMode"] = mode
					extMap[workflowplan.ConfigKey] = planMap
					delete(permissions, "plan")
					rtCopy["permissions"] = permissions
				}
			}
			normalized["runtime"] = rtCopy
		}
	}
	if len(extMap) > 0 {
		normalized["extensions"] = extMap
	}
	data, err := json.Marshal(normalized)
	if err != nil {
		return core.ProjectConfig{}, false, err
	}
	project := core.DefaultProjectConfig()
	if err := json.Unmarshal(data, &project); err != nil {
		return core.ProjectConfig{}, false, fmt.Errorf("invalid configuration: %w", err)
	}
	hasProviders := len(project.Models.Providers) > 0
	hasProfiles := len(project.Models.Profiles) > 0
	if !hasProviders && !hasProfiles {
		if len(project.Extensions) > 0 {
			if err := bootstrap.ValidateProjectExtensions(project); err != nil {
				return core.ProjectConfig{}, false, err
			}
		}
		return project, false, nil
	}
	if hasProviders && !hasProfiles {
		// Allow saving providers before the user finishes adding model profiles,
		// while validating each provider's protocol & URL via a synthetic profile.
		dummy := core.ProjectConfig{
			Models: publicmodel.Config{
				Providers:      project.Models.Providers,
				Profiles:       make(map[string]publicmodel.ModelProfile, len(project.Models.Providers)),
				DefaultProfile: "",
			},
			Extensions: project.Extensions,
		}
		for name, p := range project.Models.Providers {
			if dummy.Models.DefaultProfile == "" {
				dummy.Models.DefaultProfile = "__check__" + name
			}
			maxTok := int64(0)
			if p.Protocol == publicmodel.ProtocolAnthropicMessages {
				maxTok = 4096
			}
			dummy.Models.Profiles["__check__"+name] = publicmodel.ModelProfile{
				Provider: name, Model: "validation-placeholder", MaxOutputTokens: maxTok,
			}
		}
		if err := dummy.Validate(); err != nil {
			return core.ProjectConfig{}, false, err
		}
		if err := bootstrap.ValidateProjectExtensions(dummy); err != nil {
			return core.ProjectConfig{}, false, err
		}
		return project, false, nil
	}
	if err := project.Validate(); err != nil {
		return core.ProjectConfig{}, false, err
	}
	if err := bootstrap.ValidateProjectExtensions(project); err != nil {
		return core.ProjectConfig{}, false, err
	}
	return project, true, nil
}

func webProviderURL(fields map[string]any) string {
	protocol, _ := fields["protocol"].(string)
	base, _ := fields["baseURL"].(string)
	return ProviderURL(protocol, base)
}

func (s *Store) SaveWebConfig(scope, revision string, document map[string]any, importID string) error {
	normalized, err := normalizeWebScope(scope)
	if err != nil {
		return err
	}
	doc := cloneMap(document)
	cat, err := parseWebCatalog(doc)
	if err != nil {
		return err
	}
	tx, err := s.beginConfig()
	if err != nil {
		return err
	}
	defer tx.close()
	if err = checkConfigRevision(tx.Tx, normalized, revision); err != nil {
		return err
	}
	oldDoc, err := tx.webDocument(normalized)
	if err != nil {
		return err
	}
	oldCat, err := parseWebCatalog(oldDoc)
	if err != nil {
		return err
	}

	var importedDoc map[string]any
	if importID != "" {
		s.importMu.Lock()
		defer s.importMu.Unlock()
		importedDoc = s.importDrafts[importID].document
		if importedDoc == nil {
			return errors.New("select the configuration file again")
		}
	}
	incomingCat, _ := parseWebCatalog(importedDoc)

	changes := make(map[string]webSecretValue)
	publicProviders := make(map[string]map[string]any, len(cat.providers))
	for name, entry := range cat.providers {
		clean := cloneMap(entry)
		rawKey, hasRawKey := clean["apiKey"]
		rawRef, hasRef := clean["apiKeyKeyringRef"]
		delete(clean, "apiKey")
		delete(clean, "apiKeyKeyringRef")

		if !hasRawKey {
			imported := incomingCat.providers[name]
			if ik, ok := imported["apiKey"]; ok {
				source, destination := webProviderURL(imported), webProviderURL(clean)
				key, _ := ik.(string)
				if key != "" && providerOriginsDiffer(source, destination) {
					return errors.New(providerOriginCredentialError)
				}
				rawKey, hasRawKey = ik, true
			}
		}
		oldRef, _ := rawRef.(string)
		if (!hasRef || oldRef == "") && incomingCat.providers[name] != nil {
			oldRef, _ = incomingCat.providers[name]["apiKeyKeyringRef"].(string)
		}
		envName, hasEnv := clean["apiKeyEnv"].(string)
		hasSaved, err := tx.hasWebSecret(normalized, "provider:"+name)
		if err != nil {
			return err
		}
		if previous := oldCat.providers[name]; previous != nil {
			oldBaseURL := webProviderURL(previous)
			oldEnvName, _ := previous["apiKeyEnv"].(string)
			newBaseURL := webProviderURL(clean)
			if providerOriginsDiffer(oldBaseURL, newBaseURL) && (hasSaved || oldEnvName != "") {
				newCredential := hasRawKey
				if hasEnv {
					newCredential = strings.TrimSpace(envName) != "" && envName != oldEnvName
				}
				if !newCredential {
					return errors.New(providerOriginCredentialError)
				}
			}
		}
		keyStr, _ := rawKey.(string)
		if oldRef != "" && keyStr == "" && strings.TrimSpace(envName) == "" && !hasSaved {
			return errors.New("replace the imported keyring reference with an API key or apiKeyEnv")
		}

		if hasEnv && strings.TrimSpace(envName) != "" {
			changes["provider:"+name] = webSecretValue{set: false}
		} else if hasRawKey {
			str, ok := rawKey.(string)
			if !ok {
				return errors.New("API keys must be strings")
			}
			if strings.ContainsAny(str, "\r\n") {
				return errors.New("API keys must be a single line")
			}
			if str == "" {
				changes["provider:"+name] = webSecretValue{set: false}
			} else {
				enc, val, err := tx.encodeWebSecret(normalized, "provider:"+name, str)
				if err != nil {
					return err
				}
				changes["provider:"+name] = webSecretValue{set: true, text: str, encoding: enc, stored: val}
			}
		}
		publicProviders[name] = clean
	}
	for oldName := range oldCat.providers {
		if _, exists := publicProviders[oldName]; !exists {
			changes["provider:"+oldName] = webSecretValue{set: false}
		}
	}

	publicDoc := withProvidersAndProfiles(doc, cat, publicProviders)
	rawMCP, hasMCPField := publicDoc["mcpServers"]
	delete(publicDoc, "mcpServers")
	if !hasMCPField && importedDoc != nil {
		if im, ok := importedDoc["mcpServers"]; ok {
			rawMCP = im
			hasMCPField = true
		}
	}
	if hasMCPField {
		mcpObj, err := asJSONMap(rawMCP)
		if err != nil {
			return err
		}
		oldMCPJSON, _, err := tx.readWebSecret(normalized, "mcp")
		if err != nil {
			return err
		}
		mergedMCP, err := mergeIncomingMCPServers(mcpObj, oldMCPJSON)
		if err != nil {
			return err
		}
		if len(mergedMCP) == 0 {
			changes["mcp"] = webSecretValue{set: false}
		} else {
			encodedMCP, err := json.Marshal(mergedMCP)
			if err != nil {
				return err
			}
			enc, val, err := tx.encodeWebSecret(normalized, "mcp", string(encodedMCP))
			if err != nil {
				return err
			}
			changes["mcp"] = webSecretValue{set: true, text: string(encodedMCP), encoding: enc, stored: val}
		}
	}

	candidate, err := tx.resolvedWebConfigMap(normalized, publicDoc, changes, nil)
	if err != nil {
		return err
	}
	mergedForValidation := candidate
	if normalized != "" {
		globalDoc, err := tx.webDocument("")
		if err != nil {
			return err
		}
		globalResolved, err := tx.resolvedWebConfigMap("", globalDoc, nil, nil)
		if err != nil {
			return err
		}
		mergedForValidation, err = mergeConfigMaps(globalResolved, candidate)
		if err != nil {
			return err
		}
	}
	if _, _, err := validateMergedWebProject(mergedForValidation); err != nil {
		return err
	}

	publicBytes, err := json.Marshal(publicDoc)
	if err != nil {
		return err
	}
	if len(publicBytes)+1 > WebStartupConfigLimit {
		return errors.New("configuration exceeds 1 MiB")
	}

	now := time.Now().UTC().UnixNano()

	if _, err := tx.Exec(`
		INSERT INTO web_configs(scope, document, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(scope) DO UPDATE SET document = excluded.document, updated_at = max(web_configs.updated_at+1,excluded.updated_at)
	`, normalized, string(publicBytes), now); err != nil {
		return err
	}
	for secretName, change := range changes {
		if !change.set {
			if _, err := tx.Exec(`DELETE FROM web_secrets WHERE scope = ? AND name = ?`, normalized, secretName); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.Exec(`
			INSERT INTO web_secrets(scope, name, encoding, value, updated_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(scope, name) DO UPDATE SET encoding = excluded.encoding, value = excluded.value, updated_at = excluded.updated_at
		`, normalized, secretName, change.encoding, change.stored, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if importID != "" {
		s.importDrafts[importID].expiry.Stop()
		delete(s.importDrafts, importID)
	}
	return nil
}

func (s *Store) ResetWebWorkspaceConfig(scope, revision string) error {
	normalized, err := normalizeWebScope(scope)
	if err != nil || normalized == "" {
		return errors.New("select a workspace to reset")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = checkConfigRevision(tx, normalized, revision); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM web_configs WHERE scope = ?`, normalized); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM web_secrets WHERE scope = ?`, normalized); err != nil {
		return err
	}
	return tx.Commit()
}

// ModelSources identifies the winning layers without exposing credential values.
// A workspace can override the provider of an inherited profile independently.
type ModelSources struct {
	Profiles  map[string]string
	Providers map[string]ProviderSource
}

type ProviderSource struct {
	Scope, Credential string
	env               string
}

type ResolvedProject struct {
	core.ProjectConfig `json:"-"`
	Sources            ModelSources
}

// RequireCredentials lets the settings editor display and replace a missing
// environment binding, while preventing execution as a keyless endpoint.
func (p ResolvedProject) RequireCredentials() error {
	for name, source := range p.Sources.Providers {
		if source.env != "" && strings.TrimSpace(p.Models.Providers[name].APIKey) == "" {
			return fmt.Errorf("provider %q: configured environment credential is missing or empty", name)
		}
	}
	return nil
}

// EffectiveWebConfig resolves the documents, their origins and credentials
// from the same SQLite snapshot, including when only providers are configured.
func (s *Store) EffectiveWebConfig(workspace string) (ResolvedProject, bool, error) {
	normalized, err := normalizeWebScope(workspace)
	if err != nil {
		return ResolvedProject{}, false, err
	}
	tx, err := s.beginConfig()
	if err != nil {
		return ResolvedProject{}, false, err
	}
	defer tx.close()
	var result ResolvedProject
	result.Sources = ModelSources{Profiles: map[string]string{}, Providers: map[string]ProviderSource{}}
	read := func(scope string) (map[string]any, error) {
		doc, err := tx.webDocument(scope)
		if err != nil {
			return nil, err
		}
		return tx.resolvedWebConfigMap(scope, doc, nil, &result.Sources)
	}
	merged, err := read("")
	if err != nil {
		return ResolvedProject{}, false, err
	}
	source := "global"
	if normalized != "" {
		local, err := read(normalized)
		if rt, _ := asJSONMap(local["runtime"]); rt["recovery"] != nil {
			source = "workspace"
		}
		if err != nil {
			return ResolvedProject{}, false, err
		}
		merged, err = mergeConfigMaps(merged, local)
		if err != nil {
			return ResolvedProject{}, false, err
		}
	}
	var ready bool
	result.ProjectConfig, ready, err = validateMergedWebProject(merged)
	if result.Runtime.Recovery != "" {
		result.Runtime.RecoverySource = source
	}
	return result, ready, err
}

func (s *Store) WebConnections() ([]WebConnection, error) {
	rows, err := s.db.Query(`
		SELECT c.mode, c.address, c.name, coalesce(c.session, ''),
		       EXISTS(SELECT 1 FROM web_secrets s WHERE s.scope = 'remote:' || c.address AND s.name = 'token')
		FROM web_connections c
		ORDER BY c.touched DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("list web connections: %w", err)
	}
	defer rows.Close()
	items := make([]WebConnection, 0)
	for rows.Next() {
		var item WebConnection
		var hasToken bool
		if err := rows.Scan(&item.Mode, &item.Address, &item.Name, &item.Session, &hasToken); err != nil {
			return nil, fmt.Errorf("read web connection: %w", err)
		}
		if item.Mode == "remote" {
			item.Remembered = hasToken
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

const upsertWebConnection = `
		INSERT INTO web_connections(mode, address, name, touched) VALUES (?, ?, ?, ?)
		ON CONFLICT(mode, address) DO UPDATE SET name = excluded.name, touched = excluded.touched
	`

func (s *Store) SaveWebConnection(mode, address, name string, token *string, rememberToken bool) error {
	if mode != "local" && mode != "remote" {
		return errors.New("invalid connection mode")
	}
	normalizedAddr := strings.TrimSpace(address)
	if mode == "local" {
		var err error
		normalizedAddr, err = workspaceConfigKey(normalizedAddr)
		if err != nil {
			return err
		}
	} else {
		var err error
		normalizedAddr, err = NormalizeRemoteURL(normalizedAddr)
		if err != nil {
			return err
		}
	}
	displayName := strings.TrimSpace(name)
	if displayName == "" {
		if mode == "local" {
			displayName = filepath.Base(normalizedAddr)
		} else {
			displayName = normalizedAddr
		}
	}
	tx, err := s.beginConfig()
	if err != nil {
		return err
	}
	defer tx.close()
	var enc string
	var val []byte
	if mode == "remote" && token != nil && rememberToken && *token != "" {
		var err error
		enc, val, err = tx.encodeWebSecret("remote:"+normalizedAddr, "token", *token)
		if err != nil {
			return err
		}
	}
	now := time.Now().UTC().UnixMilli()
	if _, err := tx.Exec(upsertWebConnection, mode, normalizedAddr, displayName, now); err != nil {
		return err
	}
	if mode == "remote" && token != nil {
		secretScope := "remote:" + normalizedAddr
		if !rememberToken || *token == "" {
			if _, err := tx.Exec(`DELETE FROM web_secrets WHERE scope = ? AND name = 'token'`, secretScope); err != nil {
				return err
			}
		} else {

			if _, err := tx.Exec(`
				INSERT INTO web_secrets(scope, name, encoding, value, updated_at) VALUES (?, 'token', ?, ?, ?)
				ON CONFLICT(scope, name) DO UPDATE SET encoding = excluded.encoding, value = excluded.value, updated_at = excluded.updated_at
			`, secretScope, enc, val, now); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Store) DeleteWebConnection(mode, address string) error {
	if mode != "local" && mode != "remote" {
		return errors.New("invalid connection mode")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM web_connections WHERE mode = ? AND address = ?`, mode, address); err != nil {
		return err
	}
	if mode == "remote" {
		if _, err := tx.Exec(`DELETE FROM web_secrets WHERE scope = ?`, "remote:"+address); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) WebRemoteToken(address string) (string, error) {
	normalized, err := NormalizeRemoteURL(address)
	if err != nil {
		return "", err
	}
	tx, err := s.beginConfig()
	if err != nil {
		return "", err
	}
	defer tx.close()
	token, _, err := tx.readWebSecret("remote:"+normalized, "token")
	return token, err
}

func (s *Store) WebLastSession(mode, address string) (string, error) {
	var session string
	err := s.db.QueryRow(`SELECT coalesce(session, '') FROM web_connections WHERE mode = ? AND address = ?`, mode, address).Scan(&session)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return session, err
}

func (s *Store) RememberWebSession(mode, address, sessionID string) error {
	_, err := s.db.Exec(`UPDATE web_connections SET session = ? WHERE mode = ? AND address = ?`, sessionID, mode, address)
	return err
}
