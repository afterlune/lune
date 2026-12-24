package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
)

func TestCommandEnvironmentRefreshesBetweenTurns(t *testing.T) {
	provider := &planRuntimeProvider{responses: []*model.ModelResponse{completedText("one"), completedText("two"), completedText("three")}}
	rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), provider, nil)
	defer rt.Close(context.Background())
	session := mustCreatePlanSession(t, rt)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	name := "rg"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	for i := range 3 {
		if i == 2 {
			if err := os.WriteFile(filepath.Join(bin, name), nil, 0700); err != nil {
				t.Fatal(err)
			}
		}
		input, err := core.NewTaskInput("inspect")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rt.RunTask(t.Context(), core.TaskRequest{SessionID: session, Input: input}); err != nil {
			t.Fatal(err)
		}
	}
	requests := provider.snapshotRequests()
	if len(requests) != 3 {
		t.Fatalf("got %d requests", len(requests))
	}
	for i, req := range requests {
		text := modelRequestText(req)
		index := strings.LastIndex(text, "[Runtime context]")
		if index < 0 || strings.Contains(text, bin) || (i < 2 && strings.Count(text, "No PATH match: ") != 1) {
			t.Fatalf("turn %d leaked PATH or duplicated the snapshot", i)
		}
		latest := text[index:]
		if !strings.Contains(latest, "Initial working directory: workspace root") || !strings.Contains(latest, "Each invocation starts a new shell.") {
			t.Fatalf("turn %d missing command startup facts", i)
		}
		if i < 2 {
			if !strings.Contains(latest, name) || strings.Contains(latest, "PATH matches") {
				t.Fatal("unexpected command match")
			}
		} else if !strings.Contains(latest, "PATH matches: "+name) || strings.Count(text, "Host platform: ") != 2 {
			t.Fatal("new PATH match did not append one snapshot")
		}
	}
}
