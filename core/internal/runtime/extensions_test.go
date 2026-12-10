package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/afterlune/lune/core/internal/ext"
	publictool "github.com/afterlune/lune/core/tool"
)

func TestExtensionSetReportsOwners(t *testing.T) {
	set, err := newExtensionSet(Config{})
	if err != nil {
		t.Fatalf("empty config: %v", err)
	}
	owners := make(map[string]string)
	for _, entry := range set.entries() {
		owners[entry.Slot] = entry.Owner
	}
	for _, slot := range []string{"storage.lease", "storage.broker", "context.compactor"} {
		if owners[slot] != "default" {
			t.Fatalf("%s owner = %q, want default", slot, owners[slot])
		}
	}
	if owners["storage.session"] != "" || owners["exec.command"] != "" {
		t.Fatalf("unresolved slots have owners: session=%q command=%q", owners["storage.session"], owners["exec.command"])
	}
}

func TestExtensionSetMarksConfigOwnedProviders(t *testing.T) {
	set, err := newExtensionSet(Config{CommandExecutor: declaredExecutor{}})
	if err != nil {
		t.Fatalf("config executor: %v", err)
	}
	for _, entry := range set.entries() {
		if entry.Slot == "exec.command" {
			if entry.Owner != "config" {
				t.Fatalf("exec.command owner = %q, want config", entry.Owner)
			}
			return
		}
	}
	t.Fatal("exec.command slot missing")
}

func TestExtensionSetFailsClosedOnMissingCapability(t *testing.T) {
	config := Config{
		Require: map[string][]ext.Capability{"exec.command": {"network-deny"}},
	}
	set, err := newExtensionSet(config)
	if err != nil {
		t.Fatalf("newExtensionSet: %v", err)
	}
	if err := set.provideDefaultExecutor(undeclaredExecutor{}); err != nil {
		t.Fatalf("register default executor: %v", err)
	}
	err = set.checkRequirements(config.Require)
	if err == nil {
		t.Fatal("missing capability must fail construction")
	}
	if !strings.Contains(err.Error(), "network-deny") || !strings.Contains(err.Error(), "exec.command") {
		t.Fatalf("error should name slot and capability: %v", err)
	}
}

func TestExtensionSetAcceptsDeclaredCapability(t *testing.T) {
	config := Config{
		CommandExecutor: declaredExecutor{},
		Require:         map[string][]ext.Capability{"exec.command": {"network-deny"}},
	}
	set, err := newExtensionSet(config)
	if err != nil {
		t.Fatalf("newExtensionSet: %v", err)
	}
	err = set.checkRequirements(config.Require)
	if err != nil {
		t.Fatalf("declared capability rejected: %v", err)
	}
}

func TestExtensionSetRejectsUnknownRequirement(t *testing.T) {
	set, err := newExtensionSet(Config{})
	if err != nil {
		t.Fatal(err)
	}
	err = set.checkRequirements(map[string][]ext.Capability{"nope": {"x"}})
	if err == nil || !strings.Contains(err.Error(), "unknown extension slot") {
		t.Fatalf("unknown slot error = %v", err)
	}
}

type declaredExecutor struct{}

type undeclaredExecutor struct{}

func (undeclaredExecutor) Execute(context.Context, publictool.CommandRequest) (publictool.CommandResult, error) {
	return publictool.CommandResult{}, nil
}

func (declaredExecutor) Execute(context.Context, publictool.CommandRequest) (publictool.CommandResult, error) {
	return publictool.CommandResult{}, nil
}

func (declaredExecutor) Capabilities() []ext.Capability {
	return []ext.Capability{"exec-allowlist", "network-deny", "fs-confine"}
}
