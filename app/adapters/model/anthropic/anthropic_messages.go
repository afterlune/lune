package anthropic

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/transport"
)

const (
	// Protocol is the identifier configured for the Anthropic Messages adapter.
	Protocol            = "anthropic-messages"
	anthropicAPIVersion = "2023-06-01"
)

type Provider struct {
	providerID string
	apiKey     string
	endpoint   string
	httpClient *http.Client
	official   bool
}

func New(providerID, apiKey, endpoint string, httpClient *http.Client) *Provider {
	return &Provider{
		providerID: providerID, apiKey: apiKey, endpoint: endpoint, httpClient: httpClient,
		official: modeltransport.OfficialEndpoint(endpoint, "api.anthropic.com"),
	}
}

func (p *Provider) Name() string { return p.providerID }

func (p *Provider) PromptCacheCapabilities(model.ModelProfile) model.PromptCacheCapabilities {
	return model.PromptCacheCapabilities{SharedPrefix: p.official}
}

func (p *Provider) wireRequest(request model.ModelRequest, profile model.ModelProfile, stream bool) (anthropicRequest, error) {
	if !p.PromptCacheCapabilities(profile).SharedPrefix {
		request.PromptCache = nil
	}
	return toAnthropicRequest(request, profile, stream)
}

func (p *Provider) CreateResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile) (*model.ModelResponse, error) {
	wire, err := p.wireRequest(request, profile, false)
	if err != nil {
		return nil, err
	}
	response, err := modeltransport.PostJSON(ctx, p.httpClient, p.endpoint, anthropicHeaders(p.apiKey, "application/json"), wire)
	if err != nil {
		return nil, fmt.Errorf("call %s Messages API: %w", p.providerID, err)
	}
	body, err := modeltransport.ResponseBody(response)
	if err != nil {
		return nil, err
	}
	if err := modeltransport.HTTPStatusError(response, body, p.providerID+" Messages API"); err != nil {
		return nil, err
	}
	result, err := decodeAnthropicResponse(body)
	if err != nil {
		return nil, fmt.Errorf("decode %s Messages response: %w", p.providerID, err)
	}
	return result, nil
}

func (p *Provider) StreamResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	wire, err := p.wireRequest(request, profile, true)
	if err != nil {
		return nil, err
	}
	response, err := modeltransport.PostJSON(ctx, modeltransport.StreamClient(ctx, p.httpClient), p.endpoint, anthropicHeaders(p.apiKey, "text/event-stream"), wire)
	if err != nil {
		return nil, fmt.Errorf("call %s Messages stream: %w", p.providerID, err)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		body, readErr := modeltransport.ResponseBody(response)
		if readErr != nil {
			return nil, readErr
		}
		return nil, modeltransport.HTTPStatusError(response, body, p.providerID+" Messages API")
	}
	defer response.Body.Close()
	result, streamErr := readAnthropicStream(ctx, response.Body, emit, wire.Model, p.providerID)
	return result, modeltransport.AnnotateRequestError(response, streamErr)
}

func anthropicHeaders(apiKey, accept string) map[string]string {
	headers := map[string]string{
		"anthropic-version": anthropicAPIVersion,
		"Accept":            accept,
	}
	if apiKey != "" {
		headers["x-api-key"] = apiKey
	}
	return headers
}

var _ model.Provider = (*Provider)(nil)

// Adapter registers the protocol with the supplied HTTP client, or a default
// client when client is nil.
func Adapter(client *http.Client) model.ProtocolAdapter {
	if client == nil {
		client = modeltransport.NewHTTPClient()
	}
	return model.ProtocolAdapter{
		Protocol:     Protocol,
		Capabilities: model.ProtocolCapabilities{RequiresMaxOutputTokens: true},
		NewProvider: func(name string, config model.ProviderConfig) (model.Provider, error) {
			endpoint, err := modeltransport.Endpoint(config.BaseURL, "/v1/messages")
			if err != nil {
				return nil, err
			}
			return New(name, strings.TrimSpace(config.APIKey), endpoint, client), nil
		},
	}
}
