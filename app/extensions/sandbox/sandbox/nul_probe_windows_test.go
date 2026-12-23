//go:build windows

package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestWindowsNullDeviceProbe(t *testing.T) {
	if os.Getenv("LUNE_DIAGNOSE_WINDOWS_NULL") != "1" {
		t.Skip("enable the Windows null-device diagnostic explicitly")
	}

	workspace := t.TempDir()
	probe := filepath.Join(workspace, "nulprobe.exe")
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", probe, "./testdata/nulprobe")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build probe: %v\n%s", err, output)
	}

	report := func(label string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(workspace, label+".json"))
		if err != nil {
			t.Errorf("read %s result: %v", label, err)
			return
		}
		var result struct {
			Device string `json:"device"`
		}
		if err := json.Unmarshal(data, &result); err != nil || result.Device != os.DevNull {
			t.Errorf("invalid %s result: %s (%v)", label, data, err)
			return
		}
		t.Logf("NUL_PROBE_%s %s", strings.ToUpper(label), strings.TrimSpace(string(data)))
	}

	direct := exec.CommandContext(ctx, probe, "host.json")
	direct.Dir = workspace
	if output, err := direct.CombinedOutput(); err != nil {
		t.Errorf("launch host probe: %v\n%s", err, output)
	}
	report("host")

	command := fmt.Sprintf("& '%s' 'sandbox.json'; exit $LASTEXITCODE", strings.ReplaceAll(probe, "'", "''"))
	if err := RunContext(ctx, publictool.CommandRequest{
		Command:   command,
		Workspace: workspace,
		Sandbox: publictool.SandboxPolicy{
			PermissionMode: "workspace",
			Workspace:      workspace,
			TempDir:        t.TempDir(),
		},
	}, io.Discard); err != nil {
		t.Errorf("launch AppContainer probe: %v", err)
	}
	report("sandbox")
}
