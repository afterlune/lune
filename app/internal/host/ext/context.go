package ext

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
)

type executionRoleContextKey struct{}

// WithExecutionRole attaches an extension-defined execution role to a Core
// operation. Core forwards the string to the session settings resolver without
// interpreting its meaning.
func WithExecutionRole(ctx context.Context, role string) context.Context {
	if ctx == nil || role == "" {
		return ctx
	}
	return context.WithValue(ctx, executionRoleContextKey{}, role)
}

// ExecutionRoleFromContext returns the extension-defined execution role.
func ExecutionRoleFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	role, _ := ctx.Value(executionRoleContextKey{}).(string)
	return role
}

type turnStateKey struct{}

// WithTurnState exposes the immutable checkpoint extension state to tools.
func WithTurnState(ctx context.Context, state map[string]json.RawMessage) context.Context {
	return context.WithValue(ctx, turnStateKey{}, maps.Clone(state))
}

// TurnState returns a private copy of one extension's execution state.
func TurnState(ctx context.Context, name string) json.RawMessage {
	state, _ := ctx.Value(turnStateKey{}).(map[string]json.RawMessage)
	return slices.Clone(state[name])
}
