package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/ext"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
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
	for _, slot := range []string{"storage.lease", "context.compactor"} {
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
		CommandExecutor: undeclaredExecutor{}, Require: map[string][]ext.Capability{"exec.command": {"network-deny"}},
	}
	set, err := newExtensionSet(config)
	if err != nil {
		t.Fatalf("newExtensionSet: %v", err)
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

func TestExtensionOwnersRejectAmbiguousBindings(t *testing.T) {
	var nilExecutor *declaredExecutor
	hook := ext.ShutdownHook{Name: "storage", Close: func(context.Context) error { return nil }}
	for _, cfg := range []Config{{CommandExecutor: nilExecutor}, {ShutdownHooks: []ext.ShutdownHook{hook, hook}}, {ShutdownHooks: []ext.ShutdownHook{{Name: "broken"}}}} {
		if _, err := newExtensionSet(cfg); err == nil {
			t.Error("ambiguous binding accepted")
		}
	}
}

func TestShutdownHooksReleaseAllInReverseOnce(t *testing.T) {
	var order string
	a, b := errors.New("first"), errors.New("second")
	s, err := newExtensionSet(Config{ShutdownHooks: []ext.ShutdownHook{
		{Name: "a", Close: func(context.Context) error { order += "a"; return a }},
		{Name: "b", Close: func(context.Context) error { order += "b"; return b }},
	}})
	if err != nil {
		t.Fatal(err)
	}
	err = s.shutdown(t.Context())
	if !errors.Is(err, a) || !errors.Is(err, b) || s.shutdown(t.Context()) != nil || order != "ba" {
		t.Fatalf("order=%s err=%v", order, err)
	}
}

func TestInvalidBindingsAndShutdownPanic(t *testing.T) {
	for _, cfg := range []Config{{AttemptHooks: []ext.AttemptHook{nil}}, {SessionResources: []SessionResources{nil}}, {ExtensionConfigValidators: map[string]func(json.RawMessage) error{"bad": nil}}} {
		if _, err := newExtensionSet(cfg); err == nil {
			t.Fatal("invalid binding accepted")
		}
	}
	closed := false
	err := ext.CloseHooks(t.Context(), []ext.ShutdownHook{
		{Name: "first", Close: func(context.Context) error { closed = true; return nil }},
		{Name: "second", Close: func(context.Context) error { panic("private detail") }},
	})
	if err == nil || !closed || strings.Contains(err.Error(), "private detail") {
		t.Fatal("shutdown stopped or exposed panic")
	}
}
