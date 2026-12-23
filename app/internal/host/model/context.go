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
