// Package chatcompletions adapts OpenAI-compatible /v1/chat/completions APIs
// (including Ollama, vLLM, llama.cpp, and compatible gateways) to model.Provider.
package chatcompletions

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	wire "github.com/afterlune/lune/app/internal/host/model/transport"
)

const (
	// Protocol is the wire-format identifier configured for Chat Completions.
	Protocol       = model.ProtocolChatCompletions
	DefaultBaseURL = "https://api.openai.com/v1"
)

type Provider struct {
	providerID string
	apiKey     string
	endpoint   string
	httpClient *http.Client
}

// New constructs a Chat Completions provider bound to an explicit endpoint.
func New(providerID, apiKey, endpoint string, httpClient *http.Client) *Provider {
	return &Provider{providerID: providerID, apiKey: apiKey, endpoint: endpoint, httpClient: httpClient}
}

func (p *Provider) Name() string { return p.providerID }

// CreateResponse sends a non-streaming /chat/completions request.
func (p *Provider) CreateResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile) (*model.ModelResponse, error) {
	payload, err := toChatRequest(request, profile, false)
	if err != nil {
		return nil, err
	}
	response, err := wire.PostJSON(ctx, p.httpClient, p.endpoint, chatHeaders(p.apiKey, "application/json"), payload)
	if err != nil {
		return nil, fmt.Errorf("call %s Chat Completions API: %w", p.providerID, err)
	}
	body, err := wire.ResponseBody(response)
	if err != nil {
		return nil, err
	}
	if err := wire.HTTPStatusError(response, body, p.providerID+" Chat Completions API"); err != nil {
		return nil, err
	}
	result, err := decodeChatResponse(body, payload.Model)
	if err != nil {
		return nil, fmt.Errorf("decode %s Chat Completions response: %w", p.providerID, err)
	}
	return result, nil
}

// StreamResponse sends a streaming SSE /chat/completions request.
func (p *Provider) StreamResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	payload, err := toChatRequest(request, profile, true)
	if err != nil {
		return nil, err
	}
	response, err := wire.PostJSON(ctx, wire.StreamClient(ctx, p.httpClient), p.endpoint, chatHeaders(p.apiKey, "text/event-stream"), payload)
	if err != nil {
		return nil, fmt.Errorf("call %s Chat Completions stream: %w", p.providerID, err)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		body, readErr := wire.ResponseBody(response)
		if readErr != nil {
			return nil, readErr
		}
		return nil, wire.HTTPStatusError(response, body, p.providerID+" Chat Completions API")
	}
	defer response.Body.Close()
	result, streamErr := readChatStream(ctx, response.Body, emit, payload.Model)
	return result, wire.AnnotateRequestError(response, streamErr)
}

func chatHeaders(apiKey, accept string) map[string]string {
	headers := map[string]string{"Accept": accept}
	if strings.TrimSpace(apiKey) != "" {
		headers["Authorization"] = "Bearer " + strings.TrimSpace(apiKey)
	}
	return headers
}

var _ model.Provider = (*Provider)(nil)

// Adapter registers the OpenAI Chat Completions protocol adapter.
func Adapter(client *http.Client) model.ProtocolAdapter {
	if client == nil {
		client = wire.NewHTTPClient()
	}
	return model.ProtocolAdapter{
		Protocol:       Protocol,
		DefaultBaseURL: DefaultBaseURL,
		Capabilities:   model.ProtocolCapabilities{InputAudio: true},
		NewProvider: func(name string, config model.ProviderConfig) (model.Provider, error) {
			base := config.BaseURL
			if base == "" {
				base = DefaultBaseURL
			}
			endpoint, err := wire.Endpoint(base, "/chat/completions")
			if err != nil {
				return nil, err
			}
			return New(name, strings.TrimSpace(config.APIKey), endpoint, client), nil
		},
	}
}
