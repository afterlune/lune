package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/afterlune/lune/core/storage"
)

func TestWorkspaceCoordinatorSerializesAcrossPostgresStores(t *testing.T) {
	dsn := requireTestPostgresDSN(t)
	ctx := context.Background()
	pool := createIsolatedSchemaPool(t, dsn)
	first, err := Open(ctx, Config{Pool: pool})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(ctx, Config{Pool: pool})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	use, err := first.AcquireWorkspaceUse(ctx, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.TryAcquireWorkspaceRebind(ctx, "workspace"); !errors.Is(err, storage.ErrWorkspaceBusy) {
		t.Fatalf("cross-store rebind while use held = %v, want ErrWorkspaceBusy", err)
	}
	if err := use.Release(ctx); err != nil {
		t.Fatal(err)
	}
	rebind, err := second.TryAcquireWorkspaceRebind(ctx, "workspace")
	if err != nil {
		t.Fatalf("rebind after use release: %v", err)
	}
	if err := rebind.Release(ctx); err != nil {
		t.Fatal(err)
	}
}
