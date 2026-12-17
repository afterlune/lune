package agentgraph

import (
	"testing"

	"github.com/afterlune/lune/core/internal/tool"
	"github.com/afterlune/lune/core/permissions"
)

type auditBranchProvider struct{ permissions.Default }

func (p auditBranchProvider) Resolve(s string) (permissions.Mode, bool) {
	if s == "audit" {
		return permissions.Mode{Name: s}, true
	}
	return p.Default.Resolve(s)
}
func (p auditBranchProvider) Restrict(a, b string) (string, error) {
	if a == "audit" || b == "audit" {
		return "audit", nil
	}
	return p.Default.Restrict(a, b)
}
func TestAuditBranchCannotEscalate(t *testing.T) {
	reg, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	reg.SetPermissionProvider(auditBranchProvider{}, true)
	agent := Agent{tools: reg}
	parent := State{PermissionOverride: "workspace"}
	narrow, err := agent.enforceNarrowedBranchPermissions(parent, State{PermissionOverride: "audit"}, "child")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = agent.enforceNarrowedBranchPermissions(narrow, parent, "child"); err == nil {
		t.Fatal("child escalated")
	}
}
