//go:build windows

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/afterlune/lune/app/extensions/sandbox/executor"
	"golang.org/x/sys/windows"
)

func TestWindowsFullAccessPreservesCallerToken(t *testing.T) {
	workspace := t.TempDir()
	help := sandboxHelperForTest(t)
	testExecutable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
	command := fmt.Sprintf(`$env:%s = '1'; & %s '-test.run' '^TestWindowsFullAccessTokenProbe$'`, tokenProbeEnvironment, quote(testExecutable))
	result := runFullAccessCommand(t, workspace, help, command)
	if result.Err != nil {
		t.Fatalf("full-access command failed: %v\n%s", result.Err, result.Output)
	}
	got := tokenProbeValue(result.Output)
	want := currentTokenFingerprint(t)
	if got == "" || got != want {
		t.Fatalf("full-access token changed:\n got: %s\nwant: %s\noutput:\n%s", got, want, result.Output)
	}
}

const tokenProbeEnvironment = "LUNE_FULL_ACCESS_TOKEN_PROBE"

func TestWindowsFullAccessTokenProbe(t *testing.T) {
	if os.Getenv(tokenProbeEnvironment) != "1" {
		t.Skip("token probe runs as a sandbox subprocess")
	}
	fmt.Printf("LUNE_TOKEN_PROBE=%s\n", currentTokenFingerprint(t))
}

func TestWindowsFullAccessRunsNestedConsoleProcessesAndGoTests(t *testing.T) {
	goExecutable, err := exec.LookPath("go")
	if err != nil {
		t.Skipf("Go toolchain is unavailable: %v", err)
	}
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "go.mod"), []byte("module full-access-test\n\ngo 1.20\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testSource := `package full_access_test

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCommandTempFiles(t *testing.T) {
	path := filepath.Join(os.TempDir(), "full-access-child.txt")
	if err := os.WriteFile(path, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

`
	if err := os.WriteFile(filepath.Join(workspace, "temp_test.go"), []byte(testSource), 0o600); err != nil {
		t.Fatal(err)
	}

	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
	command := fmt.Sprintf(`& cmd.exe /d /c "echo cmd-ok"; if ($LASTEXITCODE -ne 0) { exit 10 }; `+
		`$who = & cmd.exe /d /c "whoami"; if ($LASTEXITCODE -ne 0 -or -not $who) { exit 11 }; Write-Output $who; `+
		`& %s tool compile -V; if ($LASTEXITCODE -ne 0) { exit 12 }; `+
		`$env:GOCACHE = Join-Path $env:TEMP 'go-cache'; $env:GOTMPDIR = Join-Path $env:TEMP 'go-tmp'; `+
		`New-Item -ItemType Directory -Force -Path $env:GOCACHE,$env:GOTMPDIR | Out-Null; `+
		`& %s test ./...; exit $LASTEXITCODE`, quote(goExecutable), quote(goExecutable))
	result := runFullAccessCommand(t, workspace, sandboxHelperForTest(t), command)
	if result.Err != nil {
		t.Fatalf("full-access command failed: %v\n%s", result.Err, result.Output)
	}
	for _, expected := range []string{"cmd-ok", "compile version", "ok  \tfull-access-test"} {
		if !strings.Contains(result.Output, expected) {
			t.Fatalf("command output does not contain %q:\n%s", expected, result.Output)
		}
	}
}

func TestWindowsFullAccessCancellationStopsProcessTree(t *testing.T) {
	workspace := t.TempDir()
	started := filepath.Join(workspace, "child-started")
	finished := filepath.Join(workspace, "child-finished")
	command := childMarkerScript(strings.ReplaceAll(started, "'", "''"), strings.ReplaceAll(finished, "'", "''"), 30_000)
	request := struct {
		Command string `json:"command"`
	}{Command: command}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	helper := sandboxHelperForTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	ctx = WithPermissionMode(ctx, string(PermissionModeFullAccess))
	resultChannel := make(chan Result, 1)
	go func() {
		resultChannel <- (CommandTool{Workspace: workspace, Executor: executor.SandboxedCommandExecutor{HelperPath: helper}}).Run(ctx, encoded)
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		select {
		case result := <-resultChannel:
			t.Fatalf("full-access command exited before its child started: output=%q error=%v", result.Output, result.Err)
		default:
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("full-access child did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case result := <-resultChannel:
		if !errors.Is(result.Err, context.Canceled) {
			t.Fatalf("cancelled full-access command error = %v, want context.Canceled", result.Err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled full-access command did not stop its process tree")
	}
	if _, err := os.Stat(finished); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled process tree wrote its completion marker: %v", err)
	}
}

func runFullAccessCommand(t *testing.T, workspace, helper, command string) Result {
	t.Helper()
	encoded, err := json.Marshal(struct {
		Command string `json:"command"`
	}{Command: command})
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithPermissionMode(context.Background(), string(PermissionModeFullAccess))
	return (CommandTool{Workspace: workspace, Executor: executor.SandboxedCommandExecutor{HelperPath: helper}}).Run(ctx, encoded)
}

func tokenProbeValue(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "LUNE_TOKEN_PROBE="); ok {
			return value
		}
	}
	return ""
}

func currentTokenFingerprint(t *testing.T) string {
	t.Helper()
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		t.Fatal(err)
	}
	var encodedGroups []string
	for _, group := range groups.AllGroups() {
		sid := group.Sid.String()
		encodedGroups = append(encodedGroups, sid+":"+strconv.FormatUint(uint64(group.Attributes), 16))
	}
	sort.Strings(encodedGroups)
	return fmt.Sprintf("user=%s;integrity=%x;groups=%s", user.User.Sid.String(), testTokenIntegrityRID(t, token), strings.Join(encodedGroups, ","))
}

func testTokenIntegrityRID(t *testing.T, token windows.Token) uint32 {
	t.Helper()
	var size uint32
	err := windows.GetTokenInformation(token, windows.TokenIntegrityLevel, nil, 0, &size)
	if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) || size < uint32(unsafe.Sizeof(windows.Tokenmandatorylabel{})) {
		t.Fatalf("query token integrity size: %v", err)
	}
	buffer := make([]byte, size)
	if err := windows.GetTokenInformation(token, windows.TokenIntegrityLevel, &buffer[0], size, &size); err != nil {
		t.Fatalf("read token integrity: %v", err)
	}
	label := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buffer[0]))
	count := label.Label.Sid.SubAuthorityCount()
	if count == 0 {
		t.Fatal("token integrity SID has no authority values")
	}
	return label.Label.Sid.SubAuthority(uint32(count - 1))
}
