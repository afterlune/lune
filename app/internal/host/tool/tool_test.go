package tool

import (
	"context"
	"errors"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestMetadataValid(t *testing.T) {
	for _, cls := range []PermissionClass{
		PermissionSessionControl,
		PermissionWorkspaceRead,
		PermissionWorkspaceWrite,
		PermissionCommand,
		PermissionNetwork,
	} {
		if !(Metadata{PermissionClass: cls}).Valid() {
			t.Fatalf("expected %q to be valid", cls)
		}
	}
	if (Metadata{PermissionClass: "invalid"}).Valid() {
		t.Fatal("expected invalid permission class to be rejected")
	}
}

func TestResultText(t *testing.T) {
	if got := (Result{Output: "ok"}).Text(); got != "ok" {
		t.Fatalf("got %q", got)
	}
	if got := (Result{Err: errors.New("fail")}).Text(); got != "Error: fail" {
		t.Fatalf("got %q", got)
	}
	if got := (Result{Output: "partial", Err: errors.New("fail")}).Text(); got != "partial\nError: fail" {
		t.Fatalf("got %q", got)
	}
}

func TestContextHelpers(t *testing.T) {
	if WithCallIdentity(nil, CallIdentity{SessionID: "s"}) != nil {
		t.Fatal("expected nil context")
	}
	if CallIdentityFromContext(nil) != (CallIdentity{}) {
		t.Fatal("expected empty identity for nil context")
	}
	if InvocationID(nil) != "" {
		t.Fatal("expected empty invocation ID for nil context")
	}
	ctx := WithCallIdentity(context.Background(), CallIdentity{SessionID: "s1", AgentID: "lead"})
	if WithInvocationID(ctx, "") != ctx {
		t.Fatal("empty invocation ID should return unchanged context")
	}
	ctx = WithInvocationID(ctx, "inv-1")
	if got := CallIdentityFromContext(ctx); got.SessionID != "s1" || got.InvocationID != "inv-1" {
		t.Fatalf("unexpected identity: %#v", got)
	}
	if InvocationID(ctx) != "inv-1" {
		t.Fatalf("got %q", InvocationID(ctx))
	}
	if AttemptID(nil) != "" || IdempotencyKey(nil) != "" {
		t.Fatal("expected empty attempt/idempotency fields for nil context")
	}
	ctx = WithCallIdentity(ctx, CallIdentity{SessionID: "s1", InvocationID: "inv-1", AttemptID: "att-1", IdempotencyKey: "idem-1"})
	if AttemptID(ctx) != "att-1" || IdempotencyKey(ctx) != "idem-1" {
		t.Fatalf("unexpected attempt/idempotency: %q %q", AttemptID(ctx), IdempotencyKey(ctx))
	}

	if WithReadOnlyShell(nil, true) != nil || ReadOnlyShell(nil) {
		t.Fatal("unexpected nil read-only shell behavior")
	}
	ctx = WithReadOnlyShell(ctx, true)
	if !ReadOnlyShell(ctx) {
		t.Fatal("expected ReadOnlyShell=true")
	}

	if WithNoInteractiveDecisions(nil, true) != nil || NoInteractiveDecisions(nil) {
		t.Fatal("unexpected nil behavior")
	}
	ctx = WithNoInteractiveDecisions(ctx, true)
	if !NoInteractiveDecisions(ctx) {
		t.Fatal("expected NoInteractiveDecisions=true")
	}
}

func TestCommandStatusAndBlockerError(t *testing.T) {
	if !CommandRunning.Active() || !CommandStopping.Active() || CommandSucceeded.Active() || CommandFailed.Active() {
		t.Fatal("unexpected CommandStatus.Active result")
	}
	var nilErr *ExecutionBlockerError
	if nilErr.Error() == "" {
		t.Fatal("nil ExecutionBlockerError should have message")
	}
	if got := (&ExecutionBlockerError{Tool: "command"}).Error(); got == "" {
		t.Fatal("missing tool message")
	}
	if got := (&ExecutionBlockerError{Tool: "command", Reason: "custom"}).Error(); got != "custom" {
		t.Fatalf("got %q", got)
	}
	structured := model.NewToolOutputText(`{"error":"denied"}`)
	blocker := &ExecutionBlockerError{Tool: "command", Reason: "denied", ModelOutput: &structured}
	if got := blocker.ToolOutput(); got.Text == nil || *got.Text != `{"error":"denied"}` {
		t.Fatalf("structured output = %#v", got)
	}
}

func TestTerminalCommandStatus(t *testing.T) {
	failed := errors.New("executor failure")
	for _, tc := range []struct {
		name           string
		ctxErr, runErr error
		exit           *int
		want           CommandStatus
	}{
		{"timeout", context.DeadlineExceeded, failed, new(0), CommandTimedOut},
		{"cancel", context.Canceled, failed, new(1), CommandCancelled},
		{"launch", nil, failed, nil, CommandFailed},
		{"capture", nil, failed, new(0), CommandFailed},
		{"exit", nil, nil, new(7), CommandFailed},
		{"zero", nil, nil, new(0), CommandSucceeded},
		{"missing", nil, nil, nil, CommandInterrupted},
		{"unknown", nil, errors.Join(ErrOutcomeUnknown, failed), nil, CommandInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := TerminalCommandStatus(tc.ctxErr, tc.runErr, tc.exit); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}
