package settings

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	modeladapters "github.com/afterlune/lune/app/adapters/model"
	"github.com/afterlune/lune/app/internal/host/model"
)

// ProviderURL applies the same endpoint default as the inference adapter.
func ProviderURL(protocol, baseURL string) string {
	if baseURL != "" {
		return baseURL
	}
	for _, adapter := range modeladapters.Adapters() {
		if adapter.Protocol == protocol {
			return adapter.DefaultBaseURL
		}
	}
	return ""
}

// CatalogProvider permits explicitly keyless custom services. The shipped
// presets require credentials even if the URL was omitted.
func CatalogProvider(p model.ProviderConfig) (model.ProviderConfig, bool) {
	switch p.Protocol {
	case model.ProtocolResponses, model.ProtocolAnthropicMessages, model.ProtocolChatCompletions, "gemini-native":
	default:
		return p, false
	}
	p.BaseURL = ProviderURL(p.Protocol, p.BaseURL)
	if strings.TrimSpace(p.APIKey) == "" {
		switch strings.TrimRight(p.BaseURL, "/") {
		case "https://api.openai.com/v1", "https://api.anthropic.com", "https://api.deepseek.com", "https://generativelanguage.googleapis.com/v1beta":
			return p, false
		}
	}
	return p, p.BaseURL != ""
}

// Cache only supplier metadata, scoped to the endpoint and credential.
func terminalCatalogKey(name string, p model.ProviderConfig) string {
	return fmt.Sprintf("terminal.models.%x", sha256.Sum256([]byte(name+"\x00"+p.Protocol+"\x00"+p.BaseURL+"\x00"+p.APIKey)))
}

func (s *Store) CachedTerminalModels(name string, p model.ProviderConfig) []ProviderModelInfo {
	if s == nil {
		return nil
	}
	raw, ok, err := s.setting(terminalCatalogKey(name, p))
	if err != nil || !ok {
		return nil
	}
	var models []ProviderModelInfo
	if json.Unmarshal([]byte(raw), &models) != nil {
		return nil
	}
	return models
}

func (s *Store) RefreshTerminalModels(ctx context.Context, name string, p model.ProviderConfig) ([]ProviderModelInfo, error) {
	models, err := fetchOrderedModels(ctx, providerHTTPClient(), p.Protocol, p.BaseURL, p.APIKey)
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, errors.New("no compatible models returned")
	}
	if s != nil {
		data, err := json.Marshal(models)
		if err != nil {
			return nil, err
		}
		if err = s.saveSetting(terminalCatalogKey(name, p), string(data)); err != nil {
			return models, err
		}
	}
	return models, nil
}
