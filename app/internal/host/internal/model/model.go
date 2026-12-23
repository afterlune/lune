package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

type Client struct {
	mu            sync.Mutex
	provider      Provider
	profileID     string
	profile       ModelProfile
	extendedAudio bool
	tools         ToolExecutor
	logger        *slog.Logger
	history       []InputItem
}

// PromptCacheCapabilities reports the cache behavior for this client's
// configured provider and profile.
func (c *Client) PromptCacheCapabilities(modelID string) PromptCacheCapabilities {
	if c == nil || c.provider == nil {
		return PromptCacheCapabilities{}
	}
	capability, ok := c.provider.(PromptCacheProvider)
	if !ok {
		return PromptCacheCapabilities{}
	}
	profile := c.profile
	if modelID != "" {
		profile.Model = modelID
	}
	return capability.PromptCacheCapabilities(profile)
}

// NewResponseInput encodes any JSON-serializable Responses input value. Pass a
// string for simple text or an item slice for structured and multimodal input.
func NewResponseInput[T any](value T) (*ResponseInput, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode input: %w", err)
	}
	var input ResponseInput
	if err := json.Unmarshal(data, &input); err != nil {
		return nil, fmt.Errorf("decode input: %w", err)
	}
	if input.Text == nil && input.Items == nil {
		return nil, errors.New("input must be a string or an item list")
	}
	return &input, nil
}

// CreateResponse sends one normalized agent request through the configured
// provider without managing history or executing returned tool calls.
func (c *Client) CreateResponse(ctx context.Context, request ModelRequest) (*ModelResponse, error) {
	if c == nil {
		return nil, errors.New("model client is nil")
	}
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if c.provider == nil {
		return nil, errors.New("model provider is required")
	}
	if err := c.prepareMedia(&request); err != nil {
		return nil, err
	}
	return c.provider.CreateResponse(ctx, request, c.profile)
}

// CompactResponse asks a provider with explicit compaction support to compact
// the supplied conversation without generating a normal assistant turn.
func (c *Client) CompactResponse(ctx context.Context, request ModelRequest) (*ModelResponse, error) {
	if c == nil {
		return nil, errors.New("model client is nil")
	}
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if c.provider == nil {
		return nil, errors.New("model provider is required")
	}
	provider, ok := c.provider.(CompactionProvider)
	if !ok {
		return nil, ErrCompactionUnsupported
	}
	if err := c.prepareMedia(&request); err != nil {
		return nil, err
	}
	return provider.CompactResponse(ctx, request, c.profile)
}

// StreamResponse streams normalized model events and returns the final
// response. A nil event callback discards incremental events.
func (c *Client) StreamResponse(ctx context.Context, request ModelRequest, emit func(ModelStreamEvent) error) (*ModelResponse, error) {
	if c == nil {
		return nil, errors.New("model client is nil")
	}
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if c.provider == nil {
		return nil, errors.New("model provider is required")
	}
	if err := c.prepareMedia(&request); err != nil {
		return nil, err
	}
	return c.provider.StreamResponse(ctx, request, c.profile, emit)
}

// Revalidate replayed media before sending history to a different model.
func (c *Client) prepareMedia(request *ModelRequest) error {
	if request.Model == "" {
		request.Model = c.profile.Model
	}
	if request.Input == nil {
		return nil
	}
	media := c.profile.MediaSupport(c.extendedAudio)
	if request.Model != c.profile.Model {
		media = MediaSupport{}
	}
	for _, item := range request.Input.Items {
		for _, part := range inputParts(item) {
			switch v := part.(type) {
			case InputAudio:
				if !media.AcceptsAudio(v.Format) {
					return fmt.Errorf("current model cannot accept %q audio in this conversation", v.Format)
				}
			case InputVideo:
				if !media.Video || publicmodel.VideoMIME(v.Format) == "" {
					return fmt.Errorf("current model cannot accept %q video in this conversation", v.Format)
				}
			}
		}
	}
	return nil
}
