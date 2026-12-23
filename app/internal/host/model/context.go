package model

import "context"

type agentIDContextKey struct{}
type inputAudioSupportKey struct{}

// WithAgentID attaches the active agent identifier to a model or tool context.
func WithAgentID(ctx context.Context, agentID string) context.Context {
	if agentID == "" {
		return ctx
	}
	return context.WithValue(ctx, agentIDContextKey{}, agentID)
}

// AgentIDFromContext returns the active agent identifier, if set.
func AgentIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	value, _ := ctx.Value(agentIDContextKey{}).(string)
	return value
}

// WithInputAudioSupport marks tool execution with the active model profile's
// audio capability. Tools use this to preserve audio only for capable models.
func WithInputAudioSupport(ctx context.Context, supported bool) context.Context {
	return context.WithValue(ctx, inputAudioSupportKey{}, supported)
}

// InputAudioSupported reports whether the active model profile accepts audio input.
func InputAudioSupported(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	supported, _ := ctx.Value(inputAudioSupportKey{}).(bool)
	return supported
}

type inputImageSupportKey struct{}

// WithInputImageSupport carries the active profile's image capability into tool execution.
func WithInputImageSupport(ctx context.Context, supported bool) context.Context {
	return context.WithValue(ctx, inputImageSupportKey{}, supported)
}

// InputImagesSupported reports whether the caller explicitly enabled image results.
func InputImagesSupported(ctx context.Context) bool {
	supported, _ := ctx.Value(inputImageSupportKey{}).(bool)
	return supported
}
