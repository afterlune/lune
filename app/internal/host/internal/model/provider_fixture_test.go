package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/transport"
)

var resolveModelID = modeltransport.ModelID
var transportError = modeltransport.TransportError

type testHTTPProvider struct {
	name     string
	apiKey   string
	endpoint string
	client   *http.Client
}

func (p *testHTTPProvider) Name() string { return p.name }

func (p *testHTTPProvider) CreateResponse(ctx context.Context, req ModelRequest, _ ModelProfile) (*ModelResponse, error) {
	if p.endpoint == "" {
		return nil, errors.New("missing endpoint")
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	url := p.endpoint
	if !strings.HasSuffix(url, "/responses") {
		url = strings.TrimRight(url, "/") + "/responses"
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	client := p.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, transportError(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, transportError(err)
	}
	if resp.StatusCode >= 400 {
		return nil, &publicmodel.RequestError{StatusCode: resp.StatusCode, Category: publicmodel.ErrorInvalidRequest}
	}
	var out ModelResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (p *testHTTPProvider) StreamResponse(ctx context.Context, req ModelRequest, prof ModelProfile, emit func(ModelStreamEvent) error) (*ModelResponse, error) {
	out, err := p.CreateResponse(ctx, req, prof)
	if err == nil && emit != nil {
		err = emit(ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: out})
	}
	return out, err
}

func testProtocols() []publicmodel.ProtocolAdapter {
	makeAdapter := func(protocol string) publicmodel.ProtocolAdapter {
		return publicmodel.ProtocolAdapter{
			Protocol: protocol,
			NewProvider: func(name string, cfg publicmodel.ProviderConfig) (publicmodel.Provider, error) {
				return &testHTTPProvider{name: name, apiKey: cfg.APIKey, endpoint: cfg.BaseURL}, nil
			},
		}
	}
	return []publicmodel.ProtocolAdapter{makeAdapter("responses"), makeAdapter("anthropic-messages")}
}

func NewProviderCatalog(config Config) (*ProviderCatalog, error) {
	return NewProviderCatalogWithHostProviders(config, nil, testProtocols())
}

func newClient(apiKey, endpoint string, httpClient *http.Client, tools ToolExecutor) *Client {
	return &Client{
		provider:  &testHTTPProvider{name: "provider-a", apiKey: apiKey, endpoint: endpoint, client: httpClient},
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
