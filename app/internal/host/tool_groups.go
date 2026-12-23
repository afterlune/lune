package core

import (
	"context"
	"errors"

	"github.com/afterlune/lune/app/internal/host/internal/model"
	"github.com/afterlune/lune/app/internal/host/internal/tool"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

// ReplaceToolGroup replaces a source's tools while retaining the runtime's
// permission checks, invocation recovery and event observers.
func (c *Core) ReplaceToolGroup(source string, registrations []publictool.Registration) error {
	converted, err := tool.HostToolRegistrations(registrations)
	if err != nil {
		return err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(registrations) != 0 && (c.closed || c.closing) {
		return errors.New("core is closed")
	}
	return c.registry.ReplaceGroup(source, converted)
}

// ReplaceToolGroupWithOverrides replaces a source's tools while allowing dynamic
// overrides of built-in tools (atomically restored when the group is cleared).
func (c *Core) ReplaceToolGroupWithOverrides(source string, registrations []publictool.Registration) error {
	converted, err := tool.HostOverrideToolRegistrations(registrations)
	if err != nil {
		return err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(registrations) != 0 && (c.closed || c.closing) {
		return errors.New("core is closed")
	}
	return c.registry.ReplaceGroupWithOverrides(source, converted)
}

// HostToolContext scopes a host-initiated operation to this session. It carries
// the tool call identity and the session model's input audio capability.
func (r *SessionRuntime) HostToolContext(ctx context.Context) (context.Context, error) {
	if r == nil || r.core == nil || ctx == nil || r.sessionID == "" {
		return nil, errors.New("session runtime and context are required")
	}
	session, err := r.core.GetSession(ctx, r.sessionID)
	if err != nil {
		return nil, err
	}
	r.core.mu.RLock()
	closed := r.core.closed
	r.core.mu.RUnlock()
	if closed {
		return nil, errors.New("core is closed")
	}
	ctx = publictool.WithCallIdentity(ctx, publictool.CallIdentity{SessionID: r.sessionID, AgentID: "host"})
	ctx = model.WithAgentID(ctx, "host")
	var profile model.ModelProfile
	var configured bool
	if snap := r.core.currentConfig(); snap != nil && snap.models != nil {
		profile, configured = snap.models.Profile(session.Settings.ModelProfile)
	}
	ctx = model.WithInputImageSupport(ctx, configured && profile.SupportsInputImages)
	ctx = model.WithInputAudioSupport(ctx, configured && profile.SupportsInputAudio)
	return ctx, nil
}
