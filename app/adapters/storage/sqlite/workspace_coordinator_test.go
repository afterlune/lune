package sqlite

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestWorkspaceCoordinatorSerializesTasksAndRebindAcrossStores(t *testing.T) {
	dir := t.TempDir()
	first, err := Open(context.Background(), dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(context.Background(), dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	use, err := first.AcquireWorkspaceUse(context.Background(), "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.TryAcquireWorkspaceRebind(context.Background(), "workspace"); !errors.Is(err, storage.ErrWorkspaceBusy) {
		t.Fatalf("rebind while use held = %v, want ErrWorkspaceBusy", err)
	}
	if err := use.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	rebind, err := second.TryAcquireWorkspaceRebind(context.Background(), "workspace")
	if err != nil {
		t.Fatalf("rebind after use release: %v", err)
	}
	if err := rebind.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceCoordinatorCrossProcessReleaseOnKill(t *testing.T) {
	if os.Getenv("LUNE_WORKSPACE_COORDINATOR_HELPER") == "1" {
		stateDir := os.Getenv("LUNE_WORKSPACE_COORDINATOR_STATE")
		ready := os.Getenv("LUNE_WORKSPACE_COORDINATOR_READY")
		store, err := Open(context.Background(), stateDir, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.AcquireWorkspaceUse(context.Background(), "workspace"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ready, []byte("ready"), 0o600); err != nil {
			t.Fatal(err)
		}
		for {
			time.Sleep(time.Hour)
		}
	}
	if os.Getenv("LUNE_PODMAN_WORKSPACE_TEST") != "1" {
		t.Skip("set LUNE_PODMAN_WORKSPACE_TEST=1 inside the Podman integration container")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	ready := filepath.Join(t.TempDir(), "ready")
	command := exec.Command(executable, "-test.run=^TestWorkspaceCoordinatorCrossProcessReleaseOnKill$")
	command.Env = append(os.Environ(),
		"LUNE_WORKSPACE_COORDINATOR_HELPER=1",
		"LUNE_WORKSPACE_COORDINATOR_STATE="+stateDir,
		"LUNE_WORKSPACE_COORDINATOR_READY="+ready,
	)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	cancelChild := true
	t.Cleanup(func() {
		if cancelChild {
			_ = command.Process.Kill()
			_, _ = command.Process.Wait()
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("helper process did not acquire the workspace lease")
		}
		time.Sleep(10 * time.Millisecond)
	}
	store, err := Open(context.Background(), stateDir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.TryAcquireWorkspaceRebind(context.Background(), "workspace"); !errors.Is(err, storage.ErrWorkspaceBusy) {
		t.Fatalf("cross-process rebind while helper holds use = %v, want ErrWorkspaceBusy", err)
	}
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err == nil {
		t.Fatal("killed helper exited successfully")
	}
	cancelChild = false
	deadline = time.Now().Add(5 * time.Second)
	for {
		rebind, err := store.TryAcquireWorkspaceRebind(context.Background(), "workspace")
		if err == nil {
			if err := rebind.Release(context.Background()); err != nil {
				t.Fatal(err)
			}
			return
		}
		if !errors.Is(err, storage.ErrWorkspaceBusy) || time.Now().After(deadline) {
			t.Fatalf("rebind after helper kill = %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
