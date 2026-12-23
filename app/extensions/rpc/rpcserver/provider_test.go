package rpcserver

import (
	"context"
	"testing"

	audit "github.com/afterlune/lune/app/internal/host/examples/permissions"
)

func TestRPCUsesAuditProvider(t *testing.T) {
	cfg := workspaceFixtureConfig(&rpcQuestionProvider{})
	cfg.Workspace = t.TempDir()
	cfg.StateDir = t.TempDir()
	client, err := audit.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())
	s, err := New(client, "test")
	if err != nil {
		t.Fatal(err)
	}
	modes := s.allowedPermissionModes(s.maxPermissionMode)
	if len(modes) != 1 || modes[0] != "audit" {
		t.Fatal(modes)
	}
	if _, err := s.checkedPermissionMode("full-access", s.maxPermissionMode); err == nil {
		t.Fatal("accepted builtin profile")
	}
}
