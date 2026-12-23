package ext

import (
	"strings"

	"testing"
)

func TestProvideRejectsDuplicateAndEmptyOwner(t *testing.T) {
	slot := NewSlot[string]("demo")
	if err := slot.Provide("", "a"); err == nil {
		t.Fatal("empty owner must fail")
	}
	if err := slot.Provide("core", "a"); err != nil {
		t.Fatalf("first provide: %v", err)
	}
	if err := slot.Provide("core", "b"); err == nil {
		t.Fatal("duplicate owner must fail")
	}
	if got, _ := slot.Get(); got != "a" {
		t.Fatalf("value changed by rejected provide: %q", got)
	}
}

func TestRequiresReportsMissingCapability(t *testing.T) {
	slot := NewSlot[string]("exec.command")
	if err := slot.Entry().Requires("exec-allowlist"); err == nil {
		t.Fatal("empty slot must fail Requires")
	}
	if err := slot.Provide("helper", "bin", "exec-allowlist"); err != nil {
		t.Fatal(err)
	}
	if err := slot.Entry().Requires("exec-allowlist"); err != nil {
		t.Fatalf("declared capability rejected: %v", err)
	}
	err := slot.Entry().Requires("exec-allowlist", "network-deny")
	if err == nil {
		t.Fatal("missing capability must fail")
	}
	if !strings.Contains(err.Error(), "network-deny") || !strings.Contains(err.Error(), "helper") {
		t.Fatalf("error should name the capability and owner: %v", err)
	}
}

func TestEntryReportsOwnerAndType(t *testing.T) {
	slot := NewSlot[string]("demo")
	if entry := slot.Entry(); entry.Type != "" || entry.Owner != "" {
		t.Fatalf("empty slot entry = %+v", entry)
	}
	if err := slot.Provide("core", "a"); err != nil {
		t.Fatal(err)
	}
	entry := slot.Entry()
	if entry.Slot != "demo" || entry.Owner != "core" || entry.Type != "string" {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestSlotBindingIsStable(t *testing.T) {
	slot := NewSlot[int]("test")
	caps := []string{"read"}
	if err := slot.Provide("default", 1, caps...); err != nil {
		t.Fatal(err)
	}
	caps[0] = "write"
	slot.Entry().Capabilities[0] = "write"
	if err := slot.Provide("override", 2); err == nil {
		t.Fatal("accepted second binding")
	}
	if err := slot.Entry().Requires("read"); err != nil {
		t.Fatal(err)
	}
}
