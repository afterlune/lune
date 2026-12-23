package plan

import (
	"encoding/json"
	"testing"

	"github.com/afterlune/lune/app/internal/host"
)

func TestPreferredPermissionModeRoundTripAndPreservesExtensionState(t *testing.T) {
	extensions := map[string]json.RawMessage{"other": json.RawMessage(`{"enabled":true}`)}
	updated, err := SetPreferredPermissionMode(extensions, core.PermissionReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	if got := PreferredPermissionMode(updated); got != core.PermissionReadOnly {
		t.Fatalf("preferred mode = %q, want %q", got, core.PermissionReadOnly)
	}
	if string(updated["other"]) != `{"enabled":true}` {
		t.Fatalf("unrelated extension state changed: %s", updated["other"])
	}
	updated, err = SetPreferredPermissionMode(updated, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := updated[ExtensionKey]; exists || PreferredPermissionMode(updated) != "" {
		t.Fatalf("clearing preference left Plan state: %#v", updated)
	}
}

func TestPlanSessionExtensionRejectsMalformedState(t *testing.T) {
	for _, raw := range []string{`{"preferred_permission_mode":"workspace","unknown":true}`, `{broken`} {
		if err := ValidateSessionExtensions(map[string]json.RawMessage{ExtensionKey: json.RawMessage(raw)}); err == nil {
			t.Fatalf("accepted malformed Plan session state %s", raw)
		}
	}
	if _, err := SetPreferredPermissionMode(nil, core.PermissionMode(" workspace ")); err == nil {
		t.Fatal("accepted padded preferred permission mode")
	}
}

func TestPlanConfigDecodesPreferredPermissionMode(t *testing.T) {
	cfg, err := DecodeConfig(json.RawMessage(`{"preferredPermissionMode":"read-only"}`))
	if err != nil || cfg.PreferredPermissionMode != core.PermissionReadOnly {
		t.Fatalf("DecodeConfig = %#v, error=%v", cfg, err)
	}
	for _, raw := range []string{`{"preferredPermissionMode":"invalid"}`, `{"preferredPermissionMode":"workspace","unknown":true}`} {
		if _, err := DecodeConfig(json.RawMessage(raw)); err == nil {
			t.Fatalf("accepted invalid Plan config %s", raw)
		}
	}
}
