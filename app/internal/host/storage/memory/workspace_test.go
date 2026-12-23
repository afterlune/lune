package memory

import (
	"context"
	"errors"
	"testing"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestWorkspaceCoordinatorAllowsSharedUseAndExclusiveRebind(t *testing.T) {
	coordinator := NewWorkspaceCoordinator()
	first, err := coordinator.AcquireWorkspaceUse(context.Background(), "workspace")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release(context.Background())
	second, err := coordinator.AcquireWorkspaceUse(context.Background(), "workspace")
	if err != nil {
		t.Fatalf("second shared use: %v", err)
	}
	defer second.Release(context.Background())
	if _, err := coordinator.TryAcquireWorkspaceRebind(context.Background(), "workspace"); !errors.Is(err, storage.ErrWorkspaceBusy) {
		t.Fatalf("rebind while uses active = %v, want ErrWorkspaceBusy", err)
	}
	if err := first.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := second.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	rebind, err := coordinator.TryAcquireWorkspaceRebind(context.Background(), "workspace")
	if err != nil {
		t.Fatalf("rebind after release: %v", err)
	}
	if err := rebind.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
}
