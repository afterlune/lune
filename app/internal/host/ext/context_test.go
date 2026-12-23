package ext

import (
	"context"
	"testing"
)

func TestExecutionRoleContextRoundTrip(t *testing.T) {
	if WithExecutionRole(nil, "planning") != nil || ExecutionRoleFromContext(nil) != "" {
		t.Fatal("nil execution-role context behavior changed")
	}
	base := context.Background()
	if got := WithExecutionRole(base, ""); got != base {
		t.Fatal("empty execution role changed context")
	}
	ctx := WithExecutionRole(base, "planning")
	if got := ExecutionRoleFromContext(ctx); got != "planning" {
		t.Fatalf("execution role = %q, want planning", got)
	}
}
