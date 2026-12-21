package ext

import "context"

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
