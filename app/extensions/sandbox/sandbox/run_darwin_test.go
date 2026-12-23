//go:build darwin

package sandbox

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestRunDarwinSandboxWorkspaceIsolationAndGrants(t *testing.T) {
	workspace := t.TempDir()
	tempDir := t.TempDir()
	cacheDir := t.TempDir()
	readOnlyDir := t.TempDir()
	readWriteDir := t.TempDir()
	blockedDir := t.TempDir()

	readFile := filepath.Join(readOnlyDir, "secret.txt")
	if err := os.WriteFile(readFile, []byte("allowed-read"), 0600); err != nil {
		t.Fatal(err)
	}
	blockedTarget := filepath.Join(blockedDir, "escaped.txt")
	grantedWriteTarget := filepath.Join(readWriteDir, "written.txt")

	var out bytes.Buffer
	script := "set -eu\n" +
		"printf inside > ok.txt\n" +
		"cat " + shellQuoteForTest(readFile) + "\n" +
		"printf ok > " + shellQuoteForTest(grantedWriteTarget) + "\n"
	request := publictool.CommandRequest{
		Command:   script,
		Workspace: workspace,
		Sandbox: publictool.SandboxPolicy{
			PermissionMode: "workspace",
			TempDir:        tempDir,
			CacheDir:       cacheDir,
			Network:        true,
			Grants: []publictool.PathGrant{
				{Path: readOnlyDir, Access: publictool.PathRead},
				{Path: readWriteDir, Access: publictool.PathReadWrite},
			},
		},
	}
	if err := RunContext(context.Background(), request, &out); err != nil {
		t.Fatalf("Run(workspace granted) error = %v (output=%q)", err, out.String())
	}
	if !strings.Contains(out.String(), "allowed-read") {
		t.Fatalf("output = %q, want allowed-read", out.String())
	}
	if data, err := os.ReadFile(filepath.Join(workspace, "ok.txt")); err != nil || string(data) != "inside" {
		t.Fatalf("workspace file = (%q, %v), want inside", string(data), err)
	}
	if data, err := os.ReadFile(grantedWriteTarget); err != nil || string(data) != "ok" {
		t.Fatalf("granted write file = (%q, %v), want ok", string(data), err)
	}

	// Writing to an ungranted directory outside workspace must fail.
	out.Reset()
	denyReq := request
	denyReq.Command = "touch " + shellQuoteForTest(blockedTarget)
	err := RunContext(context.Background(), denyReq, &out)
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code == 0 {
		t.Fatalf("Run(outside write) error = %v (output=%q), want non-zero ExitError", err, out.String())
	}
	if _, statErr := os.Stat(blockedTarget); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("blocked target %q exists after sandboxed write failure: err=%v", blockedTarget, statErr)
	}

	// Writing inside a read-only grant must also fail.
	out.Reset()
	roDenyReq := request
	roDenyReq.Command = "touch " + shellQuoteForTest(filepath.Join(readOnlyDir, "nope.txt"))
	err = RunContext(context.Background(), roDenyReq, &out)
	if !errors.As(err, &exitErr) || exitErr.Code == 0 {
		t.Fatalf("Run(read-only write) error = %v (output=%q), want non-zero ExitError", err, out.String())
	}
}

func TestRunDarwinSandboxNetworkDisabled(t *testing.T) {
	if _, err := os.Stat("/usr/bin/python3"); err != nil {
		t.Skip("/usr/bin/python3 not available")
	}
	workspace := t.TempDir()
	tempDir := t.TempDir()

	var out bytes.Buffer
	request := publictool.CommandRequest{
		Command:   `/usr/bin/python3 -c "import socket; s = socket.socket(); s.connect(('127.0.0.1', 1))"`,
		Workspace: workspace,
		Sandbox: publictool.SandboxPolicy{
			PermissionMode: "workspace",
			TempDir:        tempDir,
			Network:        false,
		},
	}
	err := RunContext(context.Background(), request, &out)
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code == 0 {
		t.Fatalf("Run(network=false) error = %v (output=%q), want non-zero ExitError", err, out.String())
	}
}

func TestRunDarwinSandboxCancelKillsProcessGroup(t *testing.T) {
	workspace := t.TempDir()
	tempDir := t.TempDir()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	var out bytes.Buffer
	err := RunContext(ctx, publictool.CommandRequest{
		Command:   "sleep 30",
		Workspace: workspace,
		Sandbox: publictool.SandboxPolicy{
			PermissionMode: "workspace",
			TempDir:        tempDir,
		},
	}, &out)
	if err == nil {
		t.Fatal("expected cancellation error, got nil")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("cancelled command took too long to exit: %v", elapsed)
	}
}

func TestBuildSeatbeltProfileReadOnlyWorkspaceAllowsReadBlocksWrite(t *testing.T) {
	workspace := "/tmp/lune-ro-workspace"
	tempDir := "/tmp/lune-ro-tmp"
	profile, err := buildSeatbeltProfile(publictool.SandboxPolicy{
		PermissionMode:    "workspace",
		ReadOnlyWorkspace: true,
		TempDir:           tempDir,
	}, resolvedSandboxPaths{
		Workspace: workspace,
		TempDir:   tempDir,
	})
	if err != nil {
		t.Fatalf("buildSeatbeltProfile: %v", err)
	}
	wantRead := `(allow file-read* file-map-executable (subpath "` + workspace + `"))`
	if !strings.Contains(profile, wantRead) {
		t.Fatalf("profile missing read-only workspace rule %q:\n%s", wantRead, profile)
	}
	disallowWrite := `(allow file-read* file-write* file-map-executable (subpath "` + workspace + `"))`
	if strings.Contains(profile, disallowWrite) {
		t.Fatalf("profile unexpectedly granted write access to read-only workspace:\n%s", profile)
	}
}

func shellQuoteForTest(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
