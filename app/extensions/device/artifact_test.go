package device

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/tool"
)

func TestOfflineReceiptIsBoundAndNeverReobserved(t *testing.T) {
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, other, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	registration, err := Registration("bench", t.TempDir(), public)
	if err != nil {
		t.Fatal(err)
	}
	a := registration.Tool.(*artifact)
	if _, err := a.PrepareAuthorization(t.Context(), json.RawMessage(`{"path":"other"}`), "", false); err == nil {
		t.Fatal("accepted model-selected file")
	}
	ctx := tool.WithCallIdentity(t.Context(), tool.CallIdentity{SessionID: "s", ExecutionID: "e", InvocationID: "i"})
	var wait *tool.SuspendError
	if !errors.As(a.Run(ctx, nil).Err, &wait) {
		t.Fatal("missing wait")
	}
	var req request
	if err := json.Unmarshal(wait.Metadata, &req); err != nil {
		t.Fatal(err)
	}
	work, state := t.TempDir(), t.TempDir()
	path := filepath.Join(work, "private-name")
	sign := func(input []byte, key ed25519.PrivateKey) ([]byte, error) {
		return Observe(bytes.NewReader(input), path, state, key)
	}
	if _, err := sign(wait.Metadata, key); err == nil {
		t.Fatal("accepted missing file")
	}
	if err := os.WriteFile(path, []byte("private data"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := sign(wait.Metadata, other); err == nil {
		t.Fatal("other device signed")
	}
	if _, err := sign(append(wait.Metadata, '{'), key); err == nil {
		t.Fatal("accepted trailing input")
	}
	raw, err := sign(wait.Metadata, key)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("private")) {
		t.Fatal("file name or contents in receipt")
	}
	if err := os.WriteFile(path, []byte("edited"), 0600); err != nil {
		t.Fatal(err)
	}
	again, err := sign(wait.Metadata, key)
	if err != nil || !bytes.Equal(raw, again) {
		t.Fatal("second observation replaced original")
	}
	result, err := a.VerifyDeviceReceipt(ctx, wait.WaitID, wait.Metadata, string(raw))
	if err != nil || !strings.Contains(result, "12 bytes") {
		t.Fatal("wrong verified result", err)
	}
	for _, change := range []func(*request){
		func(r *request) { r.Device = "other" }, func(r *request) { r.Workspace = "other" }, func(r *request) { r.Execution = "other" },
		func(r *request) { r.Invocation = "other" }, func(r *request) { r.Session = "other" }, func(r *request) { r.Nonce = "stale" },
	} {
		changed := req
		change(&changed)
		if _, err := verify(public, changed, raw); err == nil {
			t.Fatal("cross-target receipt")
		}
	}
	var signed receipt
	if err := json.Unmarshal(raw, &signed); err != nil {
		t.Fatal(err)
	}
	signed.Observation.Bytes++
	changed, _ := json.Marshal(signed)
	if _, err := verify(public, req, changed); err == nil {
		t.Fatal("accepted altered result")
	}
	signed.Observation.Bytes--
	body, err := json.Marshal(signed.Observation)
	if err != nil {
		t.Fatal(err)
	}
	signed.Signature = ed25519.Sign(other, body)
	changed, _ = json.Marshal(signed)
	if _, err := verify(public, req, changed); err == nil {
		t.Fatal("wrong signer")
	}
	records, err := filepath.Glob(filepath.Join(state, "*.json"))
	if err != nil || len(records) != 1 {
		t.Fatal("wrong journal size")
	}
	if err := os.Truncate(records[0], 0); err != nil {
		t.Fatal(err)
	}
	if _, err := sign(wait.Metadata, key); err == nil {
		t.Fatal("repeated uncertain observation after crash")
	}
}

func TestPairedDeviceRefusesReplacedWorkspace(t *testing.T) {
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "workspace")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	registration, err := Registration("bench", path, public)
	if err != nil {
		t.Fatal(err)
	}
	a := registration.Tool.(*artifact)
	ctx := tool.WithCallIdentity(t.Context(), tool.CallIdentity{SessionID: "s", ExecutionID: "e", InvocationID: "i"})
	if !a.Available(ctx) {
		t.Fatal("paired workspace unavailable")
	}
	if err := os.Rename(path, path+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	var wait *tool.SuspendError
	if result := a.Run(ctx, nil); a.Available(ctx) || result.Err == nil || errors.As(result.Err, &wait) {
		t.Fatal("replacement directory inherited device pairing")
	}
}
