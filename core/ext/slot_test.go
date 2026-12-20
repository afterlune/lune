package ext

import (
	"strings"
	"sync"
	"testing"
)

func TestProvideRejectsDuplicateAndEmptyOwner(t *testing.T) {
	slot := NewSlot[string]("demo")
	if _, err := slot.Provide("", "a"); err == nil {
		t.Fatal("empty owner must fail")
	}
	if _, err := slot.Provide("core", "a"); err != nil {
		t.Fatalf("first provide: %v", err)
	}
	if _, err := slot.Provide("core", "b"); err == nil {
		t.Fatal("duplicate owner must fail")
	}
	if got, _ := slot.Get(); got != "a" {
		t.Fatalf("value changed by rejected provide: %q", got)
	}
}

func TestDisposeRestoresPreviousProvider(t *testing.T) {
	slot := NewSlot[string]("demo")
	disposeDefault, err := slot.Provide("default", "builtin")
	if err != nil {
		t.Fatal(err)
	}
	dispose, err := slot.Provide("host", "custom")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := slot.Get(); got != "custom" {
		t.Fatalf("got %q, want custom", got)
	}
	dispose()
	if got, _ := slot.Get(); got != "builtin" {
		t.Fatalf("after dispose got %q, want builtin", got)
	}
	if owner := slot.Owner(); owner != "default" {
		t.Fatalf("owner after dispose = %q, want default", owner)
	}
	disposeDefault()
	if _, ok := slot.Get(); ok {
		t.Fatal("disposing the restored provider should empty the slot")
	}
}

func TestDisposeDoesNotClobberLaterProvider(t *testing.T) {
	slot := NewSlot[string]("demo")
	disposeFirst, err := slot.Provide("first", "a")
	if err != nil {
		t.Fatal(err)
	}
	disposeSecond, err := slot.Provide("second", "b")
	if err != nil {
		t.Fatal(err)
	}
	disposeFirst()
	if got, _ := slot.Get(); got != "b" {
		t.Fatalf("stale dispose replaced the newer provider: %q", got)
	}
	disposeSecond()
	if _, ok := slot.Get(); ok {
		t.Fatal("a provider disposed while shadowed must not be restored")
	}
}

func TestDisposeIsIdempotent(t *testing.T) {
	slot := NewSlot[string]("demo")
	dispose, err := slot.Provide("core", "a")
	if err != nil {
		t.Fatal(err)
	}
	dispose()
	dispose()
	if _, ok := slot.Get(); ok {
		t.Fatal("slot should be empty after dispose")
	}
}

func TestRequiresReportsMissingCapability(t *testing.T) {
	slot := NewSlot[string]("exec.command")
	if err := slot.Requires("exec-allowlist"); err == nil {
		t.Fatal("empty slot must fail Requires")
	}
	if _, err := slot.Provide("helper", "bin", "exec-allowlist"); err != nil {
		t.Fatal(err)
	}
	if err := slot.Requires("exec-allowlist"); err != nil {
		t.Fatalf("declared capability rejected: %v", err)
	}
	err := slot.Requires("exec-allowlist", "network-deny")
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
	if _, err := slot.Provide("core", "a"); err != nil {
		t.Fatal(err)
	}
	entry := slot.Entry()
	if entry.Slot != "demo" || entry.Owner != "core" || entry.Type != "string" {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestConcurrentProvideAndGet(t *testing.T) {
	slot := NewSlot[int]("counter")
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(value int) {
			defer wg.Done()
			dispose, err := slot.Provide("owner", value)
			if err != nil {
				return
			}
			_, _ = slot.Get()
			_ = slot.Requires()
			dispose()
		}(i)
	}
	wg.Wait()
}
