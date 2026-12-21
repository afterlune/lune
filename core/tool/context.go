package tool

import "context"

type permissionModeContextKey struct{}
type approvedPathGrantKey struct{}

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
