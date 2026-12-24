package prompt

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/permissions"
	"github.com/afterlune/lune/app/tools"
)

func TestTaskScopeByteStable(t *testing.T) {
	const want = "Follow the latest user direction. Keep earlier constraints unless superseded. Your plans and suggestions do not authorize further actions. Only the latest host-provided [Runtime context] applies."
	if TaskScope != want {
		t.Fatalf("TaskScope drifted:\n got: %q\nwant: %q", TaskScope, want)
	}
	contrib, err := (Contributor{}).ContributeContext(context.Background(), ext.ContextRequest{})
	if err != nil {
		t.Fatalf("ContributeContext: %v", err)
	}
	if contrib.SystemPromptSection != want {
		t.Fatalf("SystemPromptSection = %q, want %q", contrib.SystemPromptSection, want)
	}
	if contrib.RuntimeSection != "" || contrib.GuidanceSection != "" {
		t.Fatalf("unexpected non-system sections: %#v", contrib)
	}
}

type customPermissions struct{ permissions.Default }

func (customPermissions) Resolve(name string) (permissions.Mode, bool) {
	return permissions.Mode{Name: name, Description: "Host-specific restrictions", WriteWorkspace: true}, true
}

func TestRuntimePermissionFacts(t *testing.T) {
	for _, tc := range []struct {
		mode              string
		advisory, command bool
		want, absent      string
	}{
		{"workspace", false, true, "sandbox_permissions=network", "read-only"},
		{"workspace", false, false, "External edits require approval", "sandbox_permissions"},
		{"read-only", false, true, "Do not modify files", "cannot enforce"},
		{"read-only", true, true, "inspection-only after approval", "sandbox_permissions"},
		{"read-only", true, false, "Inspect only", "Commands require approval"},
		{"full-access", false, true, "Current-user access including networking", "approval"},
	} {
		c := Contributor{Tools: &tools.Toolset{}, AdvisoryReadOnly: tc.advisory}
		req := ext.ContextRequest{PermissionMode: tc.mode}
		if tc.command {
			req.VisibleTools = []string{"command"}
			req.ToolOwners = map[string]string{"command": c.Tools.Name()}
		}
		got, err := c.ContributeContext(t.Context(), req)
		if err != nil || got.SystemPromptSection != TaskScope || !strings.Contains(got.RuntimeSection, tc.want) || strings.Contains(got.RuntimeSection, tc.absent) {
			t.Fatalf("%+v: %+v, %v", tc, got, err)
		}
	}
	req := ext.ContextRequest{PermissionMode: "workspace", VisibleTools: []string{"command"}}
	custom := Contributor{Permissions: customPermissions{}}
	if got := custom.permissionContext(req, true); got != "Execution permissions: workspace\nHost-specific restrictions" {
		t.Fatalf("custom profile got %q", got)
	}
	if got, _ := (Contributor{Tools: &tools.Toolset{}}).ContributeContext(t.Context(), req); strings.Contains(got.RuntimeSection, "sandbox_permissions") {
		t.Fatal("injected built-in policy for replacement command")
	}
}

func TestEnvironmentContext(t *testing.T) {
	now := time.Date(2026, 12, 24, 23, 59, 0, 0, time.FixedZone("CST", 8*3600))
	env := tools.Environment{Workspace: "/work\nspace", Shell: "/bin/sh", FreshShellInWorkspace: true, Found: "find, git, grep", Missing: "rg"}
	want := "Date: 2026-12-24 (UTC+08:00)\nWorkspace: \"/work\\nspace\"\nHost platform: " + runtime.GOOS + "/" + runtime.GOARCH +
		"\n\nCommand environment:\n  Shell: \"/bin/sh\"\n  Initial working directory: workspace root\n  Each invocation starts a new shell." +
		"\n  PATH matches: find, git, grep\n  No PATH match: rg"
	if got := environmentContext(env, now); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	env.FreshShellInWorkspace = false
	if got := environmentContext(env, now); strings.Contains(got, "working directory") || strings.Contains(got, "new shell") {
		t.Fatal("assumed custom shell startup behavior")
	}
	if got := environmentContext(tools.Environment{}, now.Add(time.Minute)); got != "Date: 2026-12-25 (UTC+08:00)" {
		t.Fatal(got)
	}
}
