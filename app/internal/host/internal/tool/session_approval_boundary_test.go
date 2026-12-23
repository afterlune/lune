package tool

import (
	"encoding/json"
	"testing"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestSessionApprovalStoreKeepsFingerprintAcrossLoad(t *testing.T) {
	args := json.RawMessage(`{"command":"git status"}`)
	store := NewSessionApprovalStore([]publictool.SessionApproval{
		{Tool: "command", Arguments: string(args), Fingerprint: "ws=/a;sandbox=true"},
		// Legacy row persisted before boundaries existed: it cannot be bound to any
		// execution context, so it must not be honored.
		{Tool: "command", Arguments: string(args)},
	})

	if !store.Allows("command", args, "ws=/a;sandbox=true") {
		t.Fatal("an approval from the same boundary must be honored")
	}
	if store.Allows("command", args, "ws=/a;sandbox=false") {
		t.Fatal("an approval must not survive a sandbox change")
	}
	if store.Allows("command", args, "") {
		t.Fatal("an empty fingerprint must never match")
	}
	if got := store.Snapshot(); len(got) != 1 || got[0].Fingerprint != "ws=/a;sandbox=true" {
		t.Fatalf("legacy approvals without a fingerprint must be dropped, got %#v", got)
	}
}

func TestSessionApprovalStoreRejectsUnboundAdd(t *testing.T) {
	store := NewSessionApprovalStore(nil)
	store.Add(publictool.SessionApproval{Tool: "command", Arguments: `{"command":"ls"}`})
	if got := store.Snapshot(); len(got) != 0 {
		t.Fatalf("an approval without a fingerprint was stored: %#v", got)
	}
}

func TestExecutionFingerprintTracksTheBoundary(t *testing.T) {
	base := ComputeExecutionFingerprint("/work", "workspace")
	if base == "" {
		t.Fatal("fingerprint must not be empty")
	}
	if base != ComputeExecutionFingerprint("/work", "workspace") {
		t.Fatal("fingerprint must be stable")
	}
	for name, other := range map[string]string{
		"workspace": ComputeExecutionFingerprint("/other", "workspace"),
		"mode":      ComputeExecutionFingerprint("/work", "read-only"),
	} {
		if base == other {
			t.Fatalf("changing the %s must change the fingerprint", name)
		}
	}
	if got := ComputeExecutionFingerprint("", "workspace"); got == "" {
		t.Fatal("a registry without a workspace root still needs a fingerprint")
	}
}
