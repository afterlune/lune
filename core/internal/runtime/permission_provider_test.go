package runtime

import (
	"context"
	"github.com/afterlune/lune/core/permissions"
	"github.com/afterlune/lune/core/tool"
	"testing"
)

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
	return "", context.Canceled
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
	id := ""
	for i := 0; i < 2; i++ {
		c, err := New(cfg)
		if err != nil {
			t.Fatal(err)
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
