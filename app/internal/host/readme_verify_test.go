package core_test

import (
	"context"
	"encoding/json"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
)

// TestReadmeAPISignatures verifies that all public APIs and types shown in README.md
// compile and match public signatures.
func TestReadmeAPISignatures(t *testing.T) {
	ctx := context.Background()
	client, err := core.New(core.Config{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		ModelConfig: &model.Config{
			Providers:      map[string]model.ProviderConfig{"external": {Protocol: model.ProtocolResponses}},
			Profiles:       map[string]model.ModelProfile{"main": {Provider: "external", Model: "dummy-model"}},
			DefaultProfile: "main",
		},
		ModelProviders: map[string]model.Provider{"external": externalProvider{}},
	})
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	defer client.Close(ctx)

	session, found, err := client.LatestSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		session, err = client.CreateSession(ctx, json.RawMessage("null"))
		if err != nil {
			t.Fatal(err)
		}
	}

	runtime, err := client.OpenSessionRuntime(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close(ctx)

	// Queue management signatures
	input, _ := core.NewTaskInput("test")
	_ = runtime.CancelQueuedTurn(ctx, "fake-id")
	_, _ = runtime.CancelPendingTurns(ctx)
	preview, _ := runtime.QueuedInput(ctx, "fake-id")
	_, _, _ = runtime.ReplaceQueuedTurnInput(ctx, "fake-id", core.QueuedEdit{Input: input, Version: preview.Version})

	// Event replay complete signature
	events, _ := runtime.SubscribeEventsWithReplayComplete(ctx, 0)
	_ = events

	// Approval decision signature
	_ = runtime.ResolveApprovalDecision(ctx, "approval-id", tool.ApprovalAllowOnce)
	_ = runtime.ResolveApprovalDecision(ctx, "approval-id", tool.ApprovalAllowSession)
	_ = runtime.ResolveApprovalDecision(ctx, "approval-id", tool.ApprovalDeny)
}
