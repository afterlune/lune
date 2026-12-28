package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
)

func benchConfig(t testing.TB, workspace, stateDir string) core.Config {
	provider := &smokeStepProvider{}
	return core.Config{
		Workspace: workspace,
		StateDir:  stateDir,
		ModelConfig: &model.Config{
			Providers:      map[string]model.ProviderConfig{provider.Name(): {Protocol: model.ProtocolResponses}},
			Profiles:       map[string]model.ModelProfile{"main": {Provider: provider.Name(), Model: "test-model"}},
			DefaultProfile: "main",
		},
		ModelProviders: map[string]model.Provider{
			provider.Name(): provider,
		},
	}
}

func BenchmarkCoreCreation(b *testing.B) {
	workspace := b.TempDir()
	stateDir := b.TempDir()
	cfg := benchConfig(b, workspace, stateDir)

	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		c, err := core.New(cfg)
		if err != nil {
			b.Fatal(err)
		}
		if err := c.Close(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSessionRuntimeOpenClose(b *testing.B) {
	workspace := b.TempDir()
	stateDir := b.TempDir()
	cfg := benchConfig(b, workspace, stateDir)

	c, err := core.New(cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close(context.Background())

	ctx := context.Background()
	sess, err := c.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		rt, err := c.OpenSessionRuntime(ctx, sess.ID)
		if err != nil {
			b.Fatal(err)
		}
		if err := rt.Close(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSessionCoordinatorHighConcurrency(b *testing.B) {
	workspace := b.TempDir()
	stateDir := b.TempDir()
	cfg := benchConfig(b, workspace, stateDir)

	c, err := core.New(cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close(context.Background())

	b.ResetTimer()
	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		id := 0
		for pb.Next() {
			sess := fmt.Sprintf("session-%d", id%20)
			_ = c.ActiveTasks()
			_ = c.IsSessionRunning(sess)
			id++
		}
	})
}
