package graphsqlite

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	graph "github.com/afterlune/luneGraph"
	"github.com/afterlune/luneGraph/checkpoint"
	"github.com/afterlune/luneGraph/checkpoint/storetest"
)

func TestStoreContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T) graph.Store[storetest.State] {
		store, err := Open(context.Background(), filepath.Join(t.TempDir(), "checkpoints.db"), checkpoint.JSON[storetest.State]{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})
		return store
	})
}

func TestStoreRoundTripsFormat10Metadata(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "checkpoints.db"), checkpoint.JSON[int]{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	wakeAt := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	want := graph.Checkpoint[int]{
		FormatVersion: graph.CheckpointFormatVersion, RunID: "run", DefinitionID: "definition", Revision: 1,
		Invocations: []graph.Invocation[int]{{ID: "i1", CallID: "call", Node: "work", State: 7, Status: graph.InvocationSleeping, Attempt: 2, WakeAt: wakeAt}},
		Groups:      []graph.ActivationGroup{{ID: "g1", CallID: "join", Attempt: 3, WakeAt: wakeAt}},
	}
	if err := store.Create(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load(ctx, "run")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Invocations) != 1 || got.Invocations[0].Attempt != 2 || !got.Invocations[0].WakeAt.Equal(wakeAt) || len(got.Groups) != 1 || got.Groups[0].Attempt != 3 || !got.Groups[0].WakeAt.Equal(wakeAt) {
		t.Fatalf("format 10 metadata did not round-trip: %#v", got)
	}
}

type blockingCodec struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *blockingCodec) Append(dst []byte, value int) ([]byte, error) {
	c.once.Do(func() { close(c.entered) })
	<-c.release
	return checkpoint.JSON[int]{}.Append(dst, value)
}

func (c *blockingCodec) Unmarshal(data []byte) (int, error) {
	return checkpoint.JSON[int]{}.Unmarshal(data)
}

func TestCloseWaitsForInFlightOperation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "checkpoints.db")
	seed, err := Open(ctx, path, checkpoint.JSON[int]{})
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Create(ctx, graph.Checkpoint[int]{FormatVersion: graph.CheckpointFormatVersion, RunID: "run", DefinitionID: "definition", Revision: 1}); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	codec := &blockingCodec{entered: make(chan struct{}), release: make(chan struct{})}
	store, err := Open(ctx, path, codec)
	if err != nil {
		t.Fatal(err)
	}
	commitDone := make(chan error, 1)
	go func() {
		next := graph.Checkpoint[int]{
			FormatVersion: graph.CheckpointFormatVersion, RunID: "run", DefinitionID: "definition", Revision: 2, NextID: 2,
			Invocations: []graph.Invocation[int]{{ID: "i1", CallID: "c1", Node: "work", State: 1, Status: graph.InvocationReady}},
		}
		commitDone <- store.Commit(ctx, 1, next.Change())
	}()
	select {
	case <-codec.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("commit did not reach codec")
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- store.Close() }()
	select {
	case err := <-closeDone:
		close(codec.release)
		t.Fatalf("Close returned before the in-flight commit: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(codec.release)
	if err := <-commitDone; err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-closeDone; err != nil {
		t.Fatalf("Close: %v", err)
	}
}
