//go:build linux && (amd64 || arm64)

package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestSandboxEnvironmentUsesPersistentCachesAndExistingGoTempDir(t *testing.T) {
	tempDir := t.TempDir()
	cacheDir := t.TempDir()
	if err := prepareSandboxDirectories(tempDir, cacheDir); err != nil {
		t.Fatal(err)
	}
	environment := sandboxEnvironment(tempDir, cacheDir, tempDir, nil)
	values := make(map[string]string, len(environment))
	for _, value := range environment {
		key, value, ok := strings.Cut(value, "=")
		if ok {
			values[key] = value
		}
	}
	for key, want := range map[string]string{
		"GOCACHE":        filepath.Join(cacheDir, "go-build"),
		"GOMODCACHE":     filepath.Join(cacheDir, "go-mod"),
		"XDG_CACHE_HOME": filepath.Join(cacheDir, "xdg"),
		"GOTMPDIR":       filepath.Join(tempDir, "go-tmp"),
		"TMPDIR":         tempDir,
	} {
		if values[key] != want {
			t.Errorf("%s=%q, want %q", key, values[key], want)
		}
		if key != "TMPDIR" {
			if info, err := os.Stat(want); err != nil || !info.IsDir() {
				t.Errorf("%s directory %q is unavailable: info=%v error=%v", key, want, info, err)
			}
		}
	}
}

func TestValidateLandlockABIRequiresTruncateSupport(t *testing.T) {
	for _, abi := range []uintptr{0, 1, 2} {
		if err := validateLandlockABI(abi); err == nil || !strings.Contains(err.Error(), "LANDLOCK_ACCESS_FS_TRUNCATE") {
			t.Fatalf("validateLandlockABI(%d) = %v, want truncate ABI error", abi, err)
		}
	}
	for _, abi := range []uintptr{3, 4} {
		if err := validateLandlockABI(abi); err != nil {
			t.Fatalf("validateLandlockABI(%d) = %v, want nil", abi, err)
		}
	}
}

func TestValidateLandlockFallbackPolicyProtectedPaths(t *testing.T) {
	ws := t.TempDir()
	tempDir := t.TempDir()
	cacheDir := t.TempDir()
	outside := t.TempDir()
	gitDir := filepath.Join(ws, ".git")
	luneDir := filepath.Join(ws, ".lune")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideProtected := filepath.Join(outside, "protected")
	if err := os.MkdirAll(outsideProtected, 0o755); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(ws, "dangling-protected")
	if err := os.Symlink(filepath.Join(ws, "does-not-exist"), dangling); err != nil {
		t.Fatal(err)
	}

	// full-access with ProtectedPaths must fail without Bubblewrap.
	if err := validateLandlockFallbackPolicy(publictool.SandboxPolicy{
		PermissionMode: "full-access",
		ProtectedPaths: []string{gitDir},
	}, ws, tempDir, cacheDir); err == nil || !strings.Contains(err.Error(), "Bubblewrap mount isolation") {
		t.Fatalf("full-access with protected path err = %v", err)
	}

	// Writable workspace overlapping existing and non-existing protected paths must fail.
	for _, p := range []string{gitDir, luneDir} {
		if err := validateLandlockFallbackPolicy(publictool.SandboxPolicy{
			PermissionMode: "workspace",
			ProtectedPaths: []string{p},
		}, ws, tempDir, cacheDir); err == nil || !strings.Contains(err.Error(), "Bubblewrap mount isolation") {
			t.Fatalf("writable workspace with protected path %q err = %v", p, err)
		}
	}

	// PathReadWrite grant overlapping a protected path outside workspace must fail.
	if err := validateLandlockFallbackPolicy(publictool.SandboxPolicy{
		PermissionMode:    "workspace",
		ReadOnlyWorkspace: true,
		Grants:            []publictool.PathGrant{{Path: outside, Access: publictool.PathReadWrite}},
		ProtectedPaths:    []string{outsideProtected},
	}, ws, tempDir, cacheDir); err == nil || !strings.Contains(err.Error(), "Bubblewrap mount isolation") {
		t.Fatalf("rw grant overlapping protected path err = %v", err)
	}

	// Dangling symlink in ProtectedPaths must fail closed.
	if err := validateLandlockFallbackPolicy(publictool.SandboxPolicy{
		PermissionMode:    "workspace",
		ReadOnlyWorkspace: true,
		ProtectedPaths:    []string{dangling},
	}, ws, tempDir, cacheDir); err == nil || !strings.Contains(err.Error(), "resolve protected path") {
		t.Fatalf("dangling symlink protected path err = %v", err)
	}

	// Read-only workspace with protected paths only inside workspace (not overlapping tempDir/cacheDir) succeeds.
	if err := validateLandlockFallbackPolicy(publictool.SandboxPolicy{
		PermissionMode:    "workspace",
		ReadOnlyWorkspace: true,
		ProtectedPaths:    []string{gitDir, luneDir},
	}, ws, tempDir, cacheDir); err != nil {
		t.Fatalf("read-only workspace with protected paths err = %v, want nil", err)
	}

	// Read-only workspace with protected path inside writable tempDir must fail.
	if err := validateLandlockFallbackPolicy(publictool.SandboxPolicy{
		PermissionMode:    "workspace",
		ReadOnlyWorkspace: true,
		ProtectedPaths:    []string{filepath.Join(tempDir, "protected")},
	}, ws, tempDir, cacheDir); err == nil || !strings.Contains(err.Error(), "Bubblewrap mount isolation") {
		t.Fatalf("protected path inside tempDir err = %v", err)
	}
}
