package model

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/afterlune/lune/core/adapters/anthropic"
	"github.com/afterlune/lune/core/adapters/responses"
	"github.com/afterlune/lune/core/internal/modeltransport"
	publicmodel "github.com/afterlune/lune/core/model"
)

var resolveModelID = modeltransport.ModelID
var transportError = modeltransport.TransportError

func testProtocols() []publicmodel.ProtocolAdapter {
	return []publicmodel.ProtocolAdapter{responses.Adapter(nil), anthropic.Adapter(nil)}
}

func NewProviderCatalog(config Config) (*ProviderCatalog, error) {
	return NewProviderCatalogWithHostProviders(config, nil, testProtocols())
}

func newResponsesProvider(name, key, endpoint string, client *http.Client) *responses.Provider {
	return responses.New(name, key, endpoint, client)
}
func newAnthropicMessagesProvider(name, key, endpoint string, client *http.Client) *anthropic.Provider {
	return anthropic.New(name, key, endpoint, client)
}

func newClient(apiKey, endpoint string, httpClient *http.Client, tools ToolExecutor) *Client {
	return &Client{
		provider:  newResponsesProvider("provider-a", apiKey, endpoint, httpClient),
		profileID: "test-model",
		profile:   ModelProfile{Provider: "provider-a", Model: "test-model"},
		tools:     tools,
		logger:    slog.Default(),
	}
}

func readAPIKey(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	var config struct {
		APIKey string `json:"apikey"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return "", fmt.Errorf("decode %s: %w", path, err)
	}
	apiKey := strings.TrimSpace(config.APIKey)
	if apiKey == "" {
		return "", fmt.Errorf("%s must contain a non-empty apikey", path)
	}
	return apiKey, nil
}
