package tool

import "context"

// CommandPolicy classifies command risk during preflight and noninteractive checks.
type CommandPolicy interface {
	ExtremeDangerCommandReason(string) string
	DestructiveConfirmReason(string) string
	HighRiskCommandReason(string) string
}

type permissionModeContextKey struct{}
type approvedPathGrantKey struct{}
type planModeContextKey struct{}
type commandPolicyContextKey struct{}

// WithCommandPolicy attaches the active permission provider's command risk
// classifier to the tool authorization context.
func WithCommandPolicy(ctx context.Context, policy CommandPolicy) context.Context {
	if ctx == nil || policy == nil {
		return ctx
	}
	return context.WithValue(ctx, commandPolicyContextKey{}, policy)
}

// CommandPolicyFromContext returns the command risk classifier attached to ctx,
// or nil when none was supplied.
func CommandPolicyFromContext(ctx context.Context) CommandPolicy {
	if ctx == nil {
		return nil
	}
	policy, _ := ctx.Value(commandPolicyContextKey{}).(CommandPolicy)
	return policy
}

// WithPlanMode marks whether a tool call executes under Plan mode's read-only constraint.
func WithPlanMode(ctx context.Context, enabled bool) context.Context {
	if ctx == nil || !enabled {
		return ctx
	}
	return context.WithValue(ctx, planModeContextKey{}, true)
}

// PlanModeFromContext reports whether the tool call runs under Plan mode.
func PlanModeFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	enabled, _ := ctx.Value(planModeContextKey{}).(bool)
	return enabled
}

// WithPermissionMode scopes an execution-only permission mode override to a tool call.
// An empty mode leaves the registry's active mode in effect.
func WithPermissionMode(ctx context.Context, mode string) context.Context {
	if ctx == nil || mode == "" {
		return ctx
	}
	return context.WithValue(ctx, permissionModeContextKey{}, mode)
}

// PermissionModeFromContext returns the execution-only permission mode override, if set.
func PermissionModeFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	mode, _ := ctx.Value(permissionModeContextKey{}).(string)
	return mode
}

// WithApprovedPathGrant attaches an approved path grant for the current tool call.
func WithApprovedPathGrant(ctx context.Context, grant PathGrant) context.Context {
	if ctx == nil {
		return nil
	}
	return context.WithValue(ctx, approvedPathGrantKey{}, grant)
}

// ApprovedPathGrantFromContext returns the approved path grant attached to ctx, if any.
func ApprovedPathGrantFromContext(ctx context.Context) (PathGrant, bool) {
	if ctx == nil {
		return PathGrant{}, false
	}
	grant, ok := ctx.Value(approvedPathGrantKey{}).(PathGrant)
	return grant, ok
}
