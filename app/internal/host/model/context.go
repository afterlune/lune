package model

import "context"

type agentIDContextKey struct{}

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

// MediaSupport describes the active model and protocol together.
type MediaSupport struct {
	Images        bool
	Audio         bool
	Video         bool
	ExtendedAudio bool
}

// MediaSupport combines the user's opt-ins with the bound provider's audio formats.
func (p ModelProfile) MediaSupport(extendedAudio bool) MediaSupport {
	return MediaSupport{
		Images:        p.SupportsInputImages,
		Audio:         p.SupportsInputAudio,
		Video:         p.SupportsInputVideo,
		ExtendedAudio: p.SupportsInputAudio && extendedAudio,
	}
}

// AcceptsAudio reports whether the active model accepts this encoding.
func (s MediaSupport) AcceptsAudio(format string) bool {
	return s.Audio && (format == "mp3" || format == "wav" || s.ExtendedAudio && AudioMIME(format) != "")
}

type mediaKey struct{}

func WithMediaSupport(ctx context.Context, s MediaSupport) context.Context {
	return context.WithValue(ctx, mediaKey{}, s)
}

func MediaFromContext(ctx context.Context) MediaSupport {
	if ctx == nil {
		return MediaSupport{}
	}
	s, _ := ctx.Value(mediaKey{}).(MediaSupport)
	return s
}
