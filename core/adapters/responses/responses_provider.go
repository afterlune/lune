package responses

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/afterlune/lune/core/internal/modeltransport"
	"github.com/afterlune/lune/core/model"
)

type Provider struct {
	providerID string
	apiKey     string
	endpoint   string
	httpClient *http.Client
}

// Protocol is the identifier configured for the Responses API adapter.
const Protocol = "responses"

type responsesWireRequest struct {
	ResponsesRequest
	PromptCacheKey string `json:"prompt_cache_key,omitempty"`
	ServiceTier    string `json:"service_tier,omitempty"`
}

type responsesCompactWireRequest struct {
	Model        string               `json:"model"`
	Input        *model.ResponseInput `json:"input,omitempty"`
	Instructions string               `json:"instructions,omitempty"`
}

func (p *Provider) wireRequest(request model.ModelRequest) responsesWireRequest {
	request.Input = normalizeHistoryInput(request.Input)
	wire := responsesWireRequest{ResponsesRequest: ResponsesRequest(request)}
	if p.providerID == "openai" && request.PromptCache != nil {
		wire.PromptCacheKey = request.PromptCache.Key
	}
	if request.FastMode && p.supportsFastModel(request.Model) {
		wire.ServiceTier = "fast"
	}
	return wire
}

func (p *Provider) SupportsFastMode(profile model.ModelProfile) bool {
	return p.supportsFastModel(profile.Model)
}

func (p *Provider) supportsFastModel(modelID string) bool {
	endpoint, err := url.Parse(p.endpoint)
	if err != nil || endpoint.Scheme != "https" || !strings.EqualFold(endpoint.Host, "api.openai.com") {
		return false
	}
	switch modelID {
	case "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.1-sol", "gpt-6.1-terra",
		"gpt-6-astra", "gpt-6-sol", "gpt-6-luna", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna",
		"gpt-5.5":
		return true
	default:
		return false
	}
}

func normalizeHistoryInput(source *model.ResponseInput) *model.ResponseInput {
	if source == nil || len(source.Items) == 0 {
		return source
	}
	input := *source
	copied := false
	for index, item := range source.Items {
		switch item := item.(type) {
		case model.InputMessage:
			if item.Role != model.RoleAssistant || len(item.Content.Parts) == 0 {
				continue
			}
		case *model.InputMessage:
			if item == nil || item.Role != model.RoleAssistant || len(item.Content.Parts) == 0 {
				continue
			}
		case model.InputReasoning, *model.InputReasoning, model.UnknownInputItem, *model.UnknownInputItem:
			// Previously received output may be replayed as raw JSON.
		default:
			continue
		}
		raw, err := json.Marshal(item)
		if err != nil {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			continue
		}
		var itemType string
		_ = json.Unmarshal(fields["type"], &itemType)
		switch itemType {
		case "reasoning":
			// Replayed reasoning requires a summary array even when the reply
			// contained only encrypted content.
			summary := strings.TrimSpace(string(fields["summary"]))
			if summary != "" && summary != "null" {
				continue
			}
			fields["summary"] = json.RawMessage("[]")
		case "", "message":
			if !normalizeAssistantMessage(fields) {
				continue
			}
		default:
			continue
		}
		encoded, err := json.Marshal(fields)
		if err != nil {
			continue
		}
		if !copied {
			input.Items = append([]model.InputItem(nil), source.Items...)
			copied = true
		}
		input.Items[index] = model.UnknownInputItem{Raw: encoded}
	}
	return &input
}

func normalizeAssistantMessage(message map[string]json.RawMessage) bool {
	var role string
	if json.Unmarshal(message["role"], &role) != nil || role != string(model.RoleAssistant) {
		return false
	}
	var content []json.RawMessage
	if json.Unmarshal(message["content"], &content) != nil {
		return false
	}
	changed := false
	for contentIndex, partRaw := range content {
		var part map[string]json.RawMessage
		if json.Unmarshal(partRaw, &part) != nil {
			continue
		}
		var partType string
		if json.Unmarshal(part["type"], &partType) != nil || partType != "output_text" {
			continue
		}
		annotations := strings.TrimSpace(string(part["annotations"]))
		if annotations != "" && annotations != "null" {
			continue
		}
		part["annotations"] = json.RawMessage("[]")
		encoded, err := json.Marshal(part)
		if err != nil {
			continue
		}
		content[contentIndex] = encoded
		changed = true
	}
	if !changed {
		return false
	}
	encoded, err := json.Marshal(content)
	if err != nil {
		return false
	}
	message["content"] = encoded
	return true
}

func New(providerID, apiKey, endpoint string, httpClient *http.Client) *Provider {
	return &Provider{providerID: providerID, apiKey: apiKey, endpoint: endpoint, httpClient: httpClient}
}

func responsesHeaders(apiKey, accept string) map[string]string {
	headers := map[string]string{"Accept": accept}
	if apiKey != "" {
		headers["Authorization"] = "Bearer " + apiKey
	}
	return headers
}

func (p *Provider) Name() string { return p.providerID }

func (p *Provider) CreateResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile) (*model.ModelResponse, error) {
	request.Model = modeltransport.ModelID(request.Model, profile)
	if request.MaxOutputTokens == nil && profile.MaxOutputTokens > 0 {
		limit := profile.MaxOutputTokens
		request.MaxOutputTokens = &limit
	}
	request.Stream = false
	wire := p.wireRequest(request)
	response, err := modeltransport.PostJSON(ctx, p.httpClient, p.endpoint, responsesHeaders(p.apiKey, "application/json"), wire)
	if err != nil {
		return nil, fmt.Errorf("call %s Responses API: %w", p.providerID, err)
	}
	body, err := modeltransport.ResponseBody(response)
	if err != nil {
		return nil, err
	}
	if err := modeltransport.HTTPStatusError(response, body, p.providerID+" Responses API"); err != nil {
		return nil, err
	}
	var decoded model.ModelResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, fmt.Errorf("decode %s Responses response: %w", p.providerID, err)
	}
	if decoded.Status == "failed" && decoded.Error != nil {
		return &decoded, modeltransport.AnnotateRequestError(response, modeltransport.ResponseFailure(decoded.Error))
	}
	return &decoded, nil
}

func (p *Provider) CompactResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile) (*model.ModelResponse, error) {
	request.Model = modeltransport.ModelID(request.Model, profile)
	endpoint := strings.TrimRight(p.endpoint, "/") + "/compact"
	wire := responsesCompactWireRequest{
		Model:        request.Model,
		Input:        normalizeHistoryInput(request.Input),
		Instructions: request.Instructions,
	}
	response, err := modeltransport.PostJSON(ctx, p.httpClient, endpoint, responsesHeaders(p.apiKey, "application/json"), wire)
	if err != nil {
		return nil, fmt.Errorf("call %s Responses compact endpoint: %w", p.providerID, err)
	}
	body, err := modeltransport.ResponseBody(response)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed || response.StatusCode == http.StatusNotImplemented {
		return nil, fmt.Errorf("%w: %s Responses compact endpoint returned HTTP %d", model.ErrCompactionUnsupported, p.providerID, response.StatusCode)
	}
	if err := modeltransport.HTTPStatusError(response, body, p.providerID+" Responses compact endpoint"); err != nil {
		return nil, err
	}
	var decoded model.ModelResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, fmt.Errorf("decode %s Responses compact response: %w", p.providerID, err)
	}
	if decoded.Status == "failed" && decoded.Error != nil {
		return &decoded, modeltransport.AnnotateRequestError(response, modeltransport.ResponseFailure(decoded.Error))
	}
	return &decoded, nil
}

func (p *Provider) StreamResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	request.Model = modeltransport.ModelID(request.Model, profile)
	if request.MaxOutputTokens == nil && profile.MaxOutputTokens > 0 {
		limit := profile.MaxOutputTokens
		request.MaxOutputTokens = &limit
	}
	request.Stream = true
	wire := p.wireRequest(request)
	response, err := modeltransport.PostJSON(ctx, modeltransport.StreamClient(ctx, p.httpClient), p.endpoint, responsesHeaders(p.apiKey, "text/event-stream"), wire)
	if err != nil {
		return nil, fmt.Errorf("call %s Responses API stream: %w", p.providerID, err)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		body, readErr := modeltransport.ResponseBody(response)
		if readErr != nil {
			return nil, readErr
		}
		return nil, modeltransport.HTTPStatusError(response, body, p.providerID+" Responses API")
	}
	defer response.Body.Close()
	var final *model.Response
	terminal := false
	err = modeltransport.ScanSSE(ctx, response.Body, func(_ string, data string) error {
		if data == "[DONE]" {
			return nil
		}
		var event model.ResponseStreamEvent
		if err := modeltransport.DecodeSSEJSON(data, &event); err != nil {
			return err
		}
		if event.Type == model.EventResponseCompleted || event.Type == model.EventResponseIncomplete {
			terminal = true
		}
		if event.Type == "error" {
			return modeltransport.ProviderPayloadError(0, []byte(data))
		}
		if event.Response != nil {
			final = event.Response
		}
		if emit != nil {
			if err := emit(normalizeResponsesStreamEvent(event, data)); err != nil {
				return err
			}
		}
		if event.Type == model.EventResponseFailed && event.Response != nil && event.Response.Error != nil {
			return modeltransport.ResponseFailure(event.Response.Error)
		}
		return nil
	})
	if err != nil {
		return final, modeltransport.AnnotateRequestError(response, err)
	}
	if final == nil || !terminal {
		return final, modeltransport.AnnotateRequestError(response, modeltransport.TransportError(io.ErrUnexpectedEOF))
	}
	return final, nil
}

func normalizeResponsesStreamEvent(event model.ResponseStreamEvent, raw string) model.ModelStreamEvent {
	normalized := model.ModelStreamEvent{ItemID: event.ItemID, OutputIndex: event.OutputIndex, Delta: event.Delta, Response: event.Response}
	switch event.Type {
	case model.EventOutputTextDelta:
		normalized.Type = model.ModelStreamTextDelta
	case model.EventReasoningTextDelta:
		normalized.Type = model.ModelStreamReasoningDelta
	case model.EventFunctionCallArgumentsDelta, model.EventCustomToolCallInputDelta:
		normalized.Type = model.ModelStreamToolDelta
		if event.Type == model.EventCustomToolCallInputDelta {
			normalized.Delta = event.Input
		}
	case model.EventOutputItemAdded:
		if call, ok := event.Item.(model.OutputFunctionCall); ok {
			normalized.Type = model.ModelStreamToolStarted
			normalized.ToolCall = &call
		} else {
			normalized.Raw = cloneJSON([]byte(raw))
		}
	case model.EventResponseCompleted, model.EventResponseIncomplete:
		normalized.Type = model.ModelStreamCompleted
	case model.EventResponseFailed:
		normalized.Type = model.ModelStreamFailed
		if event.Response != nil {
			normalized.Error = event.Response.Error
		}
	default:
		normalized.Raw = cloneJSON([]byte(raw))
	}
	return normalized
}

var _ model.Provider = (*Provider)(nil)

type ResponsesRequest model.ModelRequest

func cloneJSON(data []byte) json.RawMessage { return append(json.RawMessage(nil), data...) }

// Adapter registers the protocol with the supplied HTTP client, or a default
// client when client is nil.
func Adapter(client *http.Client) model.ProtocolAdapter {
	if client == nil {
		client = modeltransport.NewHTTPClient()
	}
	return model.ProtocolAdapter{
		Protocol:     Protocol,
		Capabilities: model.ProtocolCapabilities{ServerCompaction: true, InputAudio: true},
		NewProvider: func(name string, config model.ProviderConfig) (model.Provider, error) {
			endpoint, err := modeltransport.Endpoint(config.BaseURL, "/responses")
			if err != nil {
				return nil, err
			}
			return New(name, strings.TrimSpace(config.APIKey), endpoint, client), nil
		},
	}
}
