package modelauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/afterlune/lune/app/adapters/model/responses"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/cachewire"
)

const protocol = "terminal-account-responses"

func (a Account) providerID() string { return string(a.Kind) + ":" + a.ID }

func (a Account) ProfileID(modelID string) string {
	hash := sha256.Sum256([]byte(modelID))
	return fmt.Sprintf("%s:%x", a.providerID(), hash[:8])
}

// Apply adds connected model profiles without modifying supplied configuration on disk.
func (m *Manager) Apply(config *model.Config, accounts []Account, hasDefault bool) {
	if config.Providers == nil {
		config.Providers = make(map[string]model.ProviderConfig)
	}
	if config.Profiles == nil {
		config.Profiles = make(map[string]model.ModelProfile)
	}
	for _, account := range accounts {
		name := account.providerID()
		if _, exists := config.Providers[name]; exists {
			continue
		}
		config.Providers[name] = model.ProviderConfig{Protocol: protocol, BaseURL: m.baseURL(account.Kind)}
		for position, item := range account.Models {
			id := account.ProfileID(item.ID)
			if _, exists := config.Profiles[id]; exists {
				continue
			}
			label := item.Name
			if label == "" {
				label = item.ID
			}
			config.Profiles[id] = model.ModelProfile{
				Provider: name, Model: item.ID, DisplayName: label, CatalogOrder: position + 1,
				ContextWindow: item.ContextWindow, MaxOutputTokens: item.MaxOutputTokens, SupportsInputImages: item.Images,
			}
			if account.Kind == ChatGPT && account.Connected {
				profile := config.Profiles[id]
				profile.FastServiceTier = item.FastTier
				config.Profiles[id] = profile
			}
		}
		if !hasDefault && account.Connected {
			id := account.ProfileID(account.Selected)
			if _, ok := config.Profiles[id]; !ok && account.Selected != "" {
				config.Profiles[id] = model.ModelProfile{Provider: name, Model: account.Selected, Unavailable: true}
			}
			if _, exists := config.Profiles[id]; exists {
				config.DefaultProfile = id
				hasDefault = true
			}
		}
	}
	if !hasDefault && config.DefaultProfile == "" && len(accounts) > 0 {
		config.DefaultProfile = accounts[0].ProfileID(accounts[0].Selected)
	}
}

func (m *Manager) baseURL(kind Kind) string {
	if kind == ChatGPT {
		return m.openai
	}
	return m.router + "/api/v1"
}

func (m *Manager) Adapter() model.ProtocolAdapter {
	return model.ProtocolAdapter{
		Protocol: protocol,
		NewProvider: func(name string, config model.ProviderConfig) (model.Provider, error) {
			kindName, id, ok := strings.Cut(name, ":")
			kind := Kind(kindName)
			if !ok || id == "" || (kind != ChatGPT && kind != OpenRouter) || config.BaseURL != m.baseURL(kind) {
				return nil, errors.New("invalid terminal account provider")
			}
			return &accountProvider{manager: m, name: name, id: id, kind: kind}, nil
		},
	}
}

// SelectedChatGPT verifies the single connected account and its selected
// model against the service without changing the saved model selection.
// Callers must keep the provider (including its account name) local.
func (m *Manager) SelectedChatGPT(ctx context.Context) (model.Provider, model.ModelProfile, error) {
	var account Account
	accounts, err := m.Accounts(ctx)
	if err != nil {
		return nil, model.ModelProfile{}, errors.New("cannot read saved model connections")
	}
	for _, a := range accounts {
		if a.Kind != ChatGPT || !a.Connected {
			continue
		}
		if account.ID != "" {
			return nil, model.ModelProfile{}, errors.New("ambiguous ChatGPT account selection")
		}
		account = a
	}
	if account.ID == "" || account.Selected == "" {
		return nil, model.ModelProfile{}, errors.New("no selected ChatGPT login; connect with /login")
	}
	token, err := m.accessToken(ctx, account.ID, ChatGPT)
	if err != nil {
		return nil, model.ModelProfile{}, errors.New("ChatGPT authentication failed; reconnect with /login")
	}
	selected := credential{Account: account, Token: token}
	account.Models, err = m.listModels(ctx, selected)
	// A long benchmark reopens the host many times. Retry a lost catalog
	// GET once, never an HTTP refusal, token exchange or model request.
	if errors.Is(err, errServiceUnreachable) && ctx.Err() == nil {
		account.Models, err = m.listModels(ctx, selected)
	}
	if err != nil {
		return nil, model.ModelProfile{}, err
	}
	var catalog model.Config
	m.Apply(&catalog, []Account{account}, false)
	profile, ok := catalog.Profiles[catalog.DefaultProfile]
	if !ok || profile.Unavailable || profile.Model != account.Selected {
		return nil, model.ModelProfile{}, errors.New("selected ChatGPT model unavailable; select a listed model with /model")
	}
	p, err := m.Adapter().NewProvider(profile.Provider, catalog.Providers[profile.Provider])
	return p, profile, err
}

type accountProvider struct {
	manager  *Manager
	name, id string
	kind     Kind
}

func (p *accountProvider) Name() string { return p.name }

func (p *accountProvider) ProtocolCapabilities() model.ProtocolCapabilities {
	if p.kind != ChatGPT {
		return model.ProtocolCapabilities{}
	}
	return model.ProtocolCapabilities{Compaction: model.CompactionSupport{Explicit: true}, CompactionByDefault: true}
}

// CompactResponse uses the authenticated Responses stream. The standalone
// endpoint is not part of the ChatGPT account transport.
func (p *accountProvider) CompactResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile) (*model.ModelResponse, error) {
	if !p.ProtocolCapabilities().Compaction.Explicit {
		return nil, model.ErrCompactionUnsupported
	}
	if request.Input == nil || len(request.Input.Items) == 0 {
		return nil, errors.New("empty compaction input")
	}
	items := append([]model.InputItem(nil), request.Input.Items...)
	request.Input = model.NewResponseInputItems(append(items, model.UnknownInputItem{Raw: json.RawMessage(`{"type":"compaction_trigger"}`)})...)
	request.ContextManagement = nil
	response, err := p.StreamResponse(ctx, request, profile, nil)
	var failure *model.RequestError
	if response == nil && errors.As(err, &failure) && failure.Category == model.ErrorInvalidRequest &&
		(failure.StatusCode == 400 || failure.StatusCode == 422) &&
		(failure.Code == "unsupported_compaction_trigger" || (failure.Parameter == "compaction_trigger" && failure.Code == "unsupported_parameter")) {
		return nil, model.ErrCompactionUnsupported
	}
	if err == nil {
		if !response.Complete() || len(response.Output) != 1 {
			return response, errors.New("invalid checkpoint response")
		}
		if _, ok := response.Output[0].(model.OutputCompaction); !ok {
			return response, errors.New("missing checkpoint")
		}
	}
	return response, err
}

func (p *accountProvider) SupportsFastMode(profile model.ModelProfile) bool {
	return p.kind == ChatGPT && (profile.FastServiceTier == "priority" || profile.FastServiceTier == "fast")
}

func (p *accountProvider) PromptCacheCapabilities(profile model.ModelProfile) model.PromptCacheCapabilities {
	if p.kind != ChatGPT {
		return model.PromptCacheCapabilities{}
	}
	return responses.ChatGPTCacheCapabilities(profile.Model)
}

func (p *accountProvider) CreateResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile) (*model.ModelResponse, error) {
	return p.StreamResponse(ctx, request, profile, nil)
}

func (p *accountProvider) StreamResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	if profile.Unavailable {
		return nil, errors.New("the selected model is no longer available; choose another with /model")
	}
	token, err := p.manager.accessToken(ctx, p.id, p.kind)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, errServiceUnreachable) {
			return nil, &model.RequestError{Category: model.ErrorNetwork, Unsent: true, Code: "account_service_unreachable", Cause: err}
		}
		return nil, &model.RequestError{Category: model.ErrorAuthentication, Code: "model_login_required", Cause: err}
	}
	client := &http.Client{Timeout: 5 * time.Minute, CheckRedirect: rejectRedirect}
	if p.kind == ChatGPT {
		// Responses strict mode requires every property to be required. Lune
		// tools also accept omitted arguments, including nested optional fields.
		// Opt out explicitly so Responses does not normalize those schemas.
		request.Tools = chatGPTTools(request.Tools)
		request.Input = chatGPTInput(request.Input)
		cachewire.UseCustomTransport(ctx)
		transport := chatGPTTransport{next: http.DefaultTransport, sockets: &p.manager.webSockets}
		if request.FastMode && p.SupportsFastMode(profile) && (request.Model == "" || request.Model == profile.Model) {
			transport.serviceTier = profile.FastServiceTier
		}
		client.Transport = transport
	}
	request.FastMode = false
	newProvider := responses.New
	if p.kind == ChatGPT {
		newProvider = responses.NewChatGPT
	}
	provider := newProvider(p.name, token, p.manager.baseURL(p.kind)+"/responses", client)
	response, err := provider.StreamResponse(ctx, request, profile, emit)
	if err != nil {
		var failure *model.RequestError
		if errors.As(err, &failure) {
			if failure.Category == model.ErrorAuthentication {
				auth := *failure
				auth.Code = "model_login_required"
				return response, &auth
			}
			switch failure.Code {
			case "subscription_sharing_usage_limit_exceeded", "subscription_sharing_usage_unavailable":
				limit := *failure
				limit.Category = model.ErrorQuota
				return response, &limit
			}
		}
		return response, err
	}
	if p.kind == ChatGPT && (!response.Complete() || response.Status != "completed") {
		return response, &model.RequestError{Category: model.ErrorProtocol, Code: "chatgpt_response_incomplete"}
	}
	return response, nil
}

func chatGPTTools(tools []model.ResponseTool) []model.ResponseTool {
	if len(tools) == 0 {
		return tools
	}
	adapted := make([]model.ResponseTool, len(tools))
	strict := false
	for i, definition := range tools {
		adapted[i] = definition
		switch tool := definition.(type) {
		case model.FunctionTool:
			tool.Strict = &strict
			adapted[i] = tool
		case *model.FunctionTool:
			if tool != nil {
				typeCopy := *tool
				typeCopy.Strict = &strict
				adapted[i] = &typeCopy
			}
		}
	}
	return adapted
}

func chatGPTInput(input *model.ResponseInput) *model.ResponseInput {
	if input == nil || len(input.Items) == 0 {
		return input
	}
	adapted := *input
	var items []model.InputItem
	for index, item := range input.Items {
		var additional model.InputAdditionalTools
		switch item := item.(type) {
		case model.InputAdditionalTools:
			additional = item
		case *model.InputAdditionalTools:
			if item == nil {
				continue
			}
			additional = *item
		default:
			continue
		}
		if items == nil {
			items = append([]model.InputItem(nil), input.Items...)
		}
		additional.Tools = chatGPTTools(additional.Tools)
		items[index] = additional
	}
	if items == nil {
		return input
	}
	adapted.Items = items
	return &adapted
}

// Keep subscription-specific wire fields in the host. Core retains the ordinary Responses API behavior.
type chatGPTTransport struct {
	next        http.RoundTripper
	serviceTier string
	sockets     *chatGPTSocketPool
}

func (t chatGPTTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	defer request.Body.Close()
	var body map[string]json.RawMessage
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
		return nil, err
	}
	body["store"] = json.RawMessage("false")
	body["stream"] = json.RawMessage("true")
	body["include"] = json.RawMessage(`["reasoning.encrypted_content"]`)
	if t.serviceTier != "" {
		body["service_tier"], _ = json.Marshal(t.serviceTier)
	}
	if isChatGPTSSEOnly(request) {
		reason := "sse_only"
		if request.Header.Get("thread-id") == "" {
			reason = "no_thread"
		}
		cachewire.ObserveConnection(request.Context(), reason, false)
	} else if t.sockets != nil {
		if response, err := t.sockets.roundTrip(request, body); response != nil || err != nil {
			return response, err
		}
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	clone := request.Clone(request.Context())
	clone.Body = io.NopCloser(bytes.NewReader(data))
	clone.ContentLength = int64(len(data))
	clone.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
	responses.ObservePromptCacheRequest(clone, body)
	responses.ObservePromptCachePayload(clone, len(body["input"]), len(body["tools"]), len(body["instructions"]))
	responses.ObservePromptCacheTransport(clone, "sse", false, -1, len(data))
	return t.next.RoundTrip(clone)
}

// Preconnect only upgrades the transport. A viewer opening a session must
// never trigger token renewal, a generation, or a retry of accepted work.
func (p *accountProvider) Preconnect(ctx context.Context, hint model.PromptCacheHint) {
	if p.kind != ChatGPT || hint.ThreadID == "" || hint.Key == "" || ctx.Err() != nil || !p.manager.mu.TryLock() {
		return
	}
	var token string
	err := p.manager.edit(ctx, p.id, func(c *credential) error {
		if c.Kind == ChatGPT && c.Connected && time.Until(c.Expiry) > time.Minute {
			token = c.Token
		}
		return nil
	})
	p.manager.mu.Unlock()
	if err != nil || token == "" {
		return
	}
	req, err := responses.ChatGPTHandshake(ctx, p.manager.baseURL(p.kind)+"/responses", token, hint)
	if err != nil || isChatGPTSSEOnly(req) {
		return
	}
	pool := &p.manager.webSockets
	key := socketKey(req)
	socket, _ := pool.acquire(ctx, key, true)
	if socket == nil {
		return
	}
	pool.release(key, socket, pool.dial(req, socket, true))
}
