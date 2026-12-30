package responses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/cachewire"
	"github.com/afterlune/lune/app/internal/host/model/transport"
)

type Provider struct {
	providerID         string
	apiKey             string
	endpoint           string
	httpClient         *http.Client
	chatGPT            bool
	official           bool
	compactUnavailable atomic.Bool
}

// Protocol is the identifier configured for the Responses API adapter.
const Protocol = "responses"
const minInlineTokens int64 = 1000

type responsesWireRequest struct {
	ResponsesRequest
	sessionAffinity bool
	PromptCacheKey  string `json:"prompt_cache_key,omitempty"`
	ServiceTier     string `json:"service_tier,omitempty"`
}

type responsesCompactWireRequest struct {
	Model        string               `json:"model"`
	Input        *model.ResponseInput `json:"input,omitempty"`
	Instructions string               `json:"instructions,omitempty"`
}

func (p *Provider) wireRequest(request model.ModelRequest) responsesWireRequest {
	if len(request.ContextManagement) > 0 && p.ProtocolCapabilities().Compaction.InlineMinimum == 0 {
		request.ContextManagement = nil
	}
	caps := p.cacheCapabilities(request.Model)
	appendOnly := caps.AppendOnlyTools
	request.Input = normalizeHistoryInput(request.Input, appendOnly)
	if appendOnly && request.Instructions != "" &&
		(request.Input == nil || request.Input.Text == nil || request.Input.Items == nil) {
		request.Input = prependInstructions(request.Input, request.Instructions)
		request.Instructions = ""
	}
	wire := responsesWireRequest{ResponsesRequest: ResponsesRequest(request), sessionAffinity: caps.SessionAffinity}
	if caps.Key && request.PromptCache != nil {
		wire.PromptCacheKey = request.PromptCache.Key
	}
	if request.FastMode && p.supportsFastModel(request.Model) {
		wire.ServiceTier = "fast"
	}
	return wire
}

func (p *Provider) PromptCacheCapabilities(profile model.ModelProfile) model.PromptCacheCapabilities {
	return p.cacheCapabilities(profile.Model)
}

func (p *Provider) cacheCapabilities(modelID string) model.PromptCacheCapabilities {
	if p.chatGPT {
		return ChatGPTCacheCapabilities(modelID)
	}
	if p.official {
		return openAICacheCapabilities(modelID)
	}
	return model.PromptCacheCapabilities{}
}

// ChatGPTCacheCapabilities is shared by account discovery and the wire adapter.
func ChatGPTCacheCapabilities(modelID string) model.PromptCacheCapabilities {
	caps := openAICacheCapabilities(modelID)
	caps.SessionAffinity = true
	return caps
}

func openAICacheCapabilities(modelID string) model.PromptCacheCapabilities {
	return model.PromptCacheCapabilities{
		Key:             true,
		AppendOnlyTools: strings.HasPrefix(modelID, "gpt-6") || strings.HasPrefix(modelID, "gpt-5.6"),
	}
}

// ProtocolCapabilities narrows the protocol defaults for this endpoint.
func (p *Provider) ProtocolCapabilities() model.ProtocolCapabilities {
	caps := model.ProtocolCapabilities{InputAudio: true}
	if p.official || p.chatGPT {
		caps.Compaction = model.CompactionSupport{Explicit: !p.chatGPT, InlineMinimum: minInlineTokens}
	}
	return caps
}

func (p *Provider) SupportsFastMode(profile model.ModelProfile) bool {
	return p.supportsFastModel(profile.Model)
}

func (p *Provider) supportsFastModel(modelID string) bool {
	if !p.official {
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

// Build a separate wire input so the fixed instructions never enter session history.
func prependInstructions(input *model.ResponseInput, instructions string) *model.ResponseInput {
	items := []model.InputItem{model.InputMessage{
		Role:    model.RoleDeveloper,
		Content: model.NewMessageContentParts(model.InputText{Text: instructions}),
	}}
	if input != nil {
		if input.Text != nil {
			items = append(items, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(*input.Text)})
		} else {
			items = append(items, input.Items...)
		}
	}
	return model.NewResponseInputItems(items...)
}

func normalizeHistoryInput(source *model.ResponseInput, includeAdditionalTools bool) *model.ResponseInput {
	if source == nil || len(source.Items) == 0 {
		return source
	}
	source = audioInput(source)
	items := make([]model.InputItem, 0, len(source.Items))
	copied := false
	for _, item := range source.Items {
		switch item := item.(type) {
		case model.InputMessage:
			if item.Role != model.RoleAssistant || len(item.Content.Parts) == 0 {
				items = append(items, item)
				continue
			}
		case *model.InputMessage:
			if item == nil || item.Role != model.RoleAssistant || len(item.Content.Parts) == 0 {
				items = append(items, item)
				continue
			}
		case model.InputReasoning, *model.InputReasoning, model.UnknownInputItem, *model.UnknownInputItem:
			// Previously received output may be replayed as raw JSON.
		case model.InputAdditionalTools, *model.InputAdditionalTools:
			if !includeAdditionalTools {
				copied = true
				continue
			}
			items = append(items, item)
			continue
		default:
			items = append(items, item)
			continue
		}
		raw, err := json.Marshal(item)
		if err != nil {
			items = append(items, item)
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			items = append(items, item)
			continue
		}
		var itemType string
		_ = json.Unmarshal(fields["type"], &itemType)
		switch itemType {
		case "additional_tools":
			if !includeAdditionalTools {
				copied = true
				continue
			}
			items = append(items, item)
			continue
		case "reasoning":
			// Replayed reasoning requires a summary array even when the reply
			// contained only encrypted content.
			summary := strings.TrimSpace(string(fields["summary"]))
			if summary != "" && summary != "null" {
				items = append(items, item)
				continue
			}
			fields["summary"] = json.RawMessage("[]")
		case "", "message":
			if !normalizeAssistantMessage(fields) {
				items = append(items, item)
				continue
			}
		default:
			items = append(items, item)
			continue
		}
		encoded, err := json.Marshal(fields)
		if err != nil {
			items = append(items, item)
			continue
		}
		items = append(items, model.UnknownInputItem{Raw: encoded})
		copied = true
	}
	if !distinguishReplayPairs(items) && !copied {
		return source
	}
	input := *source
	input.Items = items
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
	return &Provider{providerID: providerID, apiKey: apiKey, endpoint: endpoint, httpClient: httpClient, official: modeltransport.OfficialEndpoint(endpoint, "api.openai.com")}
}

// NewChatGPT creates a Responses provider for an authenticated ChatGPT host adapter.
func NewChatGPT(providerID, accessToken, endpoint string, httpClient *http.Client) *Provider {
	provider := New(providerID, accessToken, endpoint, httpClient)
	provider.chatGPT = true
	return provider
}

func responsesHeaders(apiKey, accept string, cache *model.PromptCacheHint, sessionAffinity bool) map[string]string {
	headers := map[string]string{"Accept": accept}
	if apiKey != "" {
		headers["Authorization"] = "Bearer " + apiKey
	}
	if sessionAffinity && cache != nil {
		if cache.Key != "" {
			headers["session-id"] = cache.Key
		}
		if cache.ThreadID != "" {
			headers["thread-id"] = cache.ThreadID
			headers["x-client-request-id"] = cache.ThreadID
		}
		if cache.TurnState != "" {
			headers["x-codex-turn-state"] = cache.TurnState
		}
	}
	return headers
}

// marshalWire encodes the request once and, for providers Lune does not trace
// through a custom transport, records the same cache diagnostics that the
// ChatGPT sign-in path produces.
func (p *Provider) marshalWire(ctx context.Context, headers map[string]string, wire responsesWireRequest) (json.RawMessage, error) {
	data, err := json.Marshal(wire)
	if err != nil {
		return nil, fmt.Errorf("encode %s Responses request: %w", p.providerID, err)
	}
	if p.chatGPT {
		return data, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return data, nil
	}
	traced := make(http.Header, len(headers))
	for name, value := range headers {
		traced.Set(name, value)
	}
	cachewire.ObserveRequestHeaders(ctx, traced, fields)
	cachewire.ObservePayloadHeaders(ctx, len(fields["input"]), len(fields["tools"]), len(fields["instructions"]))
	cachewire.ObserveTransportHeaders(ctx, "sse", false, -1, len(data), traced.Get("x-codex-turn-state"))
	return data, nil
}

func (p *Provider) Name() string { return p.providerID }

func (p *Provider) prepareRequest(request model.ModelRequest, profile model.ModelProfile, stream bool) responsesWireRequest {
	request.Model = modeltransport.ModelID(request.Model, profile)
	if request.MaxOutputTokens == nil && profile.MaxOutputTokens > 0 {
		limit := profile.MaxOutputTokens
		request.MaxOutputTokens = &limit
	}
	request.Stream = stream
	return p.wireRequest(request)
}

func (p *Provider) post(ctx context.Context, wire responsesWireRequest) (*http.Response, error) {
	accept, client := "application/json", p.httpClient
	if wire.Stream {
		accept = "text/event-stream"
		client = modeltransport.StreamClient(ctx, client)
	}
	headers := responsesHeaders(p.apiKey, accept, wire.PromptCache, wire.sessionAffinity)
	body, err := p.marshalWire(ctx, headers, wire)
	if err != nil {
		return nil, err
	}
	return modeltransport.PostJSON(ctx, client, p.endpoint, headers, body)
}

func (p *Provider) CreateResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile) (*model.ModelResponse, error) {
	wire := p.prepareRequest(request, profile, false)
	response, err := p.post(ctx, wire)
	if err != nil {
		return nil, fmt.Errorf("call %s Responses API: %w", p.providerID, err)
	}
	body, err := modeltransport.ResponseBody(response)
	if err != nil {
		return nil, err
	}
	if err := modeltransport.HTTPStatusError(response, body, p.providerID+" Responses API"); err != nil {
		return nil, inlineError(wire, err)
	}
	var decoded model.ModelResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, modeltransport.ProtocolError("invalid_json", fmt.Errorf("decode %s Responses response: %w", p.providerID, err))
	}
	if decoded.Status == "failed" && decoded.Error != nil {
		return &decoded, modeltransport.AnnotateRequestError(response, modeltransport.ResponseFailure(decoded.Error))
	}
	if wire.sessionAffinity {
		decoded.PromptCacheTurnState = response.Header.Get("x-codex-turn-state")
	}
	return &decoded, nil
}

func (p *Provider) CompactResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile) (*model.ModelResponse, error) {
	request.Model = modeltransport.ModelID(request.Model, profile)
	if !p.ProtocolCapabilities().Compaction.Explicit || p.compactUnavailable.Load() {
		return nil, model.ErrCompactionUnsupported
	}
	endpoint := strings.TrimRight(p.endpoint, "/") + "/compact"
	request.Instructions = "Compact this conversation into a context checkpoint for another LLM that will continue the task. Preserve the current goal, user constraints and preferences, decisions, unresolved work, important paths and IDs, and useful completed tool results. Return the compacted context for continued use. " + model.HandoffRules
	wire := responsesCompactWireRequest{
		Model:        request.Model,
		Input:        normalizeHistoryInput(request.Input, false),
		Instructions: request.Instructions,
	}
	response, err := modeltransport.PostJSON(ctx, p.httpClient, endpoint, responsesHeaders(p.apiKey, "application/json", nil, false), wire)
	if err != nil {
		return nil, fmt.Errorf("call %s Responses compact endpoint: %w", p.providerID, err)
	}
	body, err := modeltransport.ResponseBody(response)
	if err != nil {
		return nil, err
	}
	// A gateway failure cannot establish that the operation is unsupported.
	unsupported := response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed || response.StatusCode == http.StatusNotImplemented
	if unsupported {
		p.compactUnavailable.Store(true)
		return nil, fmt.Errorf("%w: %s Responses compact endpoint returned HTTP %d", model.ErrCompactionUnsupported, p.providerID, response.StatusCode)
	}
	if err := modeltransport.HTTPStatusError(response, body, p.providerID+" Responses compact endpoint"); err != nil {
		return nil, err
	}
	var decoded model.ModelResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, modeltransport.ProtocolError("invalid_json", fmt.Errorf("decode %s Responses compact response: %w", p.providerID, err))
	}
	if decoded.Status == "failed" && decoded.Error != nil {
		return &decoded, modeltransport.AnnotateRequestError(response, modeltransport.ResponseFailure(decoded.Error))
	}
	return &decoded, nil
}

func (p *Provider) StreamResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	wire := p.prepareRequest(request, profile, true)
	response, err := p.post(ctx, wire)
	if err != nil {
		return nil, fmt.Errorf("call %s Responses API stream: %w", p.providerID, err)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		body, readErr := modeltransport.ResponseBody(response)
		if readErr != nil {
			return nil, readErr
		}
		return nil, inlineError(wire, modeltransport.HTTPStatusError(response, body, p.providerID+" Responses API"))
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
		if terminal {
			return nil
		}
		switch event.Type {
		case model.EventResponseIncomplete:
			// The event itself is authoritative even if the nested status is absent.
			if event.Response == nil {
				event.Response = &model.Response{}
			}
			event.Response.Status = "incomplete"
			terminal = true
		case model.EventResponseCompleted:
			terminal = event.Response != nil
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
	if wire.sessionAffinity {
		final.PromptCacheTurnState = response.Header.Get("x-codex-turn-state")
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
	case model.EventOutputItemDone:
		if call, ok := event.Item.(model.OutputFunctionCall); ok && (call.Status == "" || call.Status == "completed") {
			normalized.Type = model.ModelStreamToolCompleted
			normalized.ToolCall = &call
		} else {
			normalized.Raw = cloneJSON([]byte(raw))
		}
	case model.EventOutputItemAdded:
		switch call := event.Item.(type) {
		case model.OutputReasoning:
			normalized.Type = model.ModelStreamGenerationStarted
			normalized.Raw = cloneJSON([]byte(raw))
		case model.OutputCustomToolCall:
			normalized.Type = model.ModelStreamToolStarted
			normalized.ToolCall = &model.OutputFunctionCall{CallID: call.CallID, Name: call.Name, Arguments: call.Input}
		case model.OutputFunctionCall:
			normalized.Type = model.ModelStreamToolStarted
			normalized.ToolCall = &call
		default:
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
		Capabilities: model.ProtocolCapabilities{Compaction: model.CompactionSupport{Explicit: true, InlineMinimum: minInlineTokens}, InputAudio: true},
		NewProvider: func(name string, config model.ProviderConfig) (model.Provider, error) {
			endpoint, err := modeltransport.Endpoint(config.BaseURL, "/responses")
			if err != nil {
				return nil, err
			}
			return New(name, strings.TrimSpace(config.APIKey), endpoint, client), nil
		},
	}
}

// ChatGPTHandshake builds the same authenticated affinity headers as a
// generation request without constructing or sending any model input.
func ChatGPTHandshake(ctx context.Context, endpoint, token string, hint model.PromptCacheHint) (*http.Request, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range responsesHeaders(token, "", &hint, true) {
		r.Header.Set(k, v)
	}
	return r, nil
}

// Only a definitive rejection before streaming allows another generation.
// A diagnostic mentioning a parameter is not evidence of rejection.
func inlineError(wire responsesWireRequest, err error) error {
	var failure *model.RequestError
	if len(wire.ContextManagement) == 0 || !errors.As(err, &failure) || (failure.StatusCode != 400 && failure.StatusCode != 422) || failure.Category != model.ErrorInvalidRequest {
		return err
	}
	param := failure.Parameter
	if param == "context_management" || param == "compact_threshold" || strings.HasPrefix(param, "context_management[") || strings.HasPrefix(param, "context_management.") {
		return errors.Join(err, model.ErrCompactionUnsupported)
	}
	return err
}
