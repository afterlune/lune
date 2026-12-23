package core

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/afterlune/lune/app/internal/host/permissions"
	"github.com/afterlune/lune/app/internal/host/tool"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type auditReadFileTool struct{}

func (auditReadFileTool) Definition() tool.Definition {
	return tool.Definition{
		Name: "read_file", Description: "Audit test reader.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"additionalProperties":false}`),
	}
}
func (auditReadFileTool) Run(context.Context, json.RawMessage) tool.Result {
	return tool.Result{Output: "ok"}
}

type auditProfiles struct{ permissions.Default }

func (auditProfiles) Modes() []permissions.Mode { return []permissions.Mode{{Name: "audit"}} }
func (auditProfiles) Resolve(name string) (permissions.Mode, bool) {
	return permissions.Mode{Name: "audit"}, name == "audit"
}
func (auditProfiles) DefaultMode() string { return "audit" }
func (auditProfiles) Fingerprint() string { return "audit-v1" }
func (auditProfiles) Restrict(a, b string) (string, error) {
	if a == b && a == "audit" {
		return a, nil
	}
	return "", errors.New("invalid audit limit")
}
func (auditProfiles) Authorize(_ context.Context, e tool.PermissionEvaluation) (tool.PermissionVerdict, error) {
	if e.Mode != "audit" || e.Tool == "read_file" {
		return tool.PermissionVerdict{Decision: tool.PermissionDeny, Reason: "audit denied"}, nil
	}
	return tool.PermissionVerdict{Decision: tool.PermissionAllow}, nil
}
func TestAuditProviderRoundTrip(t *testing.T) {
	ctx := context.Background()
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &scriptedHostProvider{})
	cfg.PermissionProvider = auditProfiles{}
	cfg.Tools = []tool.Registration{{Tool: auditReadFileTool{}, Metadata: tool.Metadata{Category: tool.Category{Name: "files", Description: "Read workspace files."}, PermissionClass: tool.PermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true}}}
	if err := os.WriteFile(filepath.Join(cfg.Workspace, "fixture.txt"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	id := ""
	for i := 0; i < 2; i++ {
		c, err := newTestCore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		result := c.registry.Run(ctx, "read_file", []byte(`{"path":"fixture.txt"}`))
		if result.Err == nil || !strings.Contains(result.Err.Error(), "audit denied") {
			t.Fatalf("provider was bypassed: %+v", result)
		}
		if c.PermissionMode() != "audit" || c.SetPermissionMode(PermissionFullAccess) == nil {
			t.Fatal("default mode escaped provider")
		}
		if i == 0 {
			s, err := c.CreateSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			id = s.ID
			if err = c.SetSessionPermissionMode(ctx, id, "audit"); err != nil {
				t.Fatal(err)
			}
		}
		s, err := c.GetSession(ctx, id)
		if err != nil || s.Settings.PermissionMode != "audit" {
			t.Fatalf("stored profile %q: %v", s.Settings.PermissionMode, err)
		}
		if err = c.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}
}
