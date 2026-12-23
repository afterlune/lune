//go:build linux && (amd64 || arm64)

package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/extensions/sandbox/executor"
	"github.com/afterlune/lune/app/extensions/sandbox/sandbox"
)

func TestHostReadWithWorkspaceWrites(t *testing.T) {
	if !sandbox.Diagnostics().BwrapAvailable {
		t.Skip("requires Bubblewrap")
	}
	helper := sandboxHelperForTest(t)
	home, err := os.MkdirTemp("/var/tmp", "lune-host-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	t.Setenv("HOME", home)
	for _, name := range []string{"visible", ".pgpass"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte("marker"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ws := canonicalTestDir(t)
	reg, err := NewDefaultRegistry(ws, RegistryOptions{
		SandboxHelperPath: helper,
		CommandExecutor:   executor.SandboxedCommandExecutor{HelperPath: helper},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	for _, mode := range []PermissionMode{PermissionModeWorkspace, PermissionModeReadOnly} {
		t.Run(string(mode), func(t *testing.T) {
			if err := reg.SetPermissionMode(mode); err != nil {
				t.Fatal(err)
			}
			cmd := "set -e; cd " + shellQuote(home) + "; test $(cat visible) = marker; echo ok >/dev/null; if touch outside 2>/dev/null; then exit 11; fi; grep -q marker .pgpass; test -d /sys; test -d /run; cd " + shellQuote(ws) + "; "
			if mode == PermissionModeReadOnly {
				cmd += "if touch blocked 2>/dev/null; then exit 13; fi; "
			} else {
				cmd += "touch allowed; "
			}
			args, _ := json.Marshal(map[string]string{"command": cmd + "echo probe-ok"})
			result := reg.Run(context.Background(), "command", args)
			if result.Err != nil || !strings.Contains(result.Output, "probe-ok") {
				t.Fatalf("%v: %s", result.Err, result.Output)
			}
		})
	}
}
