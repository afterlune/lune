// Package device implements an offline, device-signed artifact observation.
// The remote request cannot name a file. Only the device operator selects it.
package device

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	workspacefs "github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/internal/host/tool"
)

const ToolName = "device_artifact_digest"

type artifact struct {
	device, workspace, keyID, dir string
	public                        ed25519.PublicKey
}

var deviceName = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$")

func fingerprint(key ed25519.PublicKey) string { return fmt.Sprintf("%x", sha256.Sum256(key)) }

// Registration pins one explicitly configured device and workspace. The
// public key stays with the host. No online transport or local fallback runs.
func Registration(name, dir string, key ed25519.PublicKey) (tool.Registration, error) {
	if !deviceName.MatchString(name) || dir == "" || len(key) != ed25519.PublicKeySize {
		return tool.Registration{}, errors.New("invalid device identity, workspace or Ed25519 public key")
	}
	path, err := workspacefs.CanonicalPath(dir)
	if err != nil {
		return tool.Registration{}, err
	}
	binding, err := workspacefs.FilesystemIdentity(path)
	if err != nil {
		return tool.Registration{}, err
	}
	a := &artifact{device: name, dir: path, workspace: fmt.Sprintf("%x", sha256.Sum256([]byte(binding))), keyID: fingerprint(key), public: bytes.Clone(key)}
	return tool.Registration{Owner: "device.artifact", Tool: a, Metadata: tool.Metadata{
		Category:        tool.Category{Name: "device", Description: "Verify an artifact selected on a paired device."},
		PermissionClass: tool.PermissionNetwork,
	}}, nil
}

func (a *artifact) Definition() tool.Definition {
	return tool.Definition{Name: ToolName, Description: "Request the SHA-256 and size of a file selected by the operator on device " + a.device + ". Wait for the signed receipt. No local file is read.",
		Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}
}

// A directory replaced at the same address requires a fresh pairing.
func (a *artifact) Available(context.Context) bool {
	binding, err := workspacefs.FilesystemIdentity(a.dir)
	return err == nil && a.workspace == fmt.Sprintf("%x", sha256.Sum256([]byte(binding)))
}

func (a *artifact) ExecutionFingerprint() string { return a.device + ":" + a.workspace + ":" + a.keyID }
func (a *artifact) PrepareAuthorization(_ context.Context, args json.RawMessage, _ string, _ bool) (tool.AuthorizationPrep, error) {
	var input map[string]json.RawMessage
	if json.Unmarshal(args, &input) != nil || input == nil || len(input) != 0 {
		return tool.AuthorizationPrep{}, errors.New("only the device operator can select the artifact")
	}
	return tool.AuthorizationPrep{RequireApproval: true, Reason: "Request an artifact digest from " + a.device + " (" + a.keyID[:12] + ")"}, nil
}
func (a *artifact) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, _ tool.AuthorizationPrep) (context.Context, error) {
	return ctx, nil
}

type request struct {
	Operation  string `json:"operation"`
	Device     string `json:"device"`
	KeyID      string `json:"keyId"`
	Workspace  string `json:"workspaceBinding"`
	Session    string `json:"sessionId"`
	Execution  string `json:"executionId"`
	Invocation string `json:"invocationId"`
	Nonce      string `json:"nonce"`
}

func (a *artifact) request(ctx context.Context, nonce string) request {
	id := tool.CallIdentityFromContext(ctx)
	return request{ToolName, a.device, a.keyID, a.workspace, id.SessionID, id.ExecutionID, id.InvocationID, nonce}
}
func (a *artifact) Run(ctx context.Context, _ json.RawMessage) tool.Result {
	if !a.Available(ctx) {
		return tool.Result{Err: errors.New("paired workspace has changed")}
	}
	req := a.request(ctx, rand.Text())
	if req.Session == "" || req.Execution == "" || req.Invocation == "" {
		return tool.Result{Err: errors.New("device request requires a durable invocation")}
	}
	data, err := json.Marshal(req)
	if err != nil {
		return tool.Result{Err: err}
	}
	return tool.Result{Err: &tool.SuspendError{WaitID: req.Nonce, Kind: tool.DeviceReceiptKind, Metadata: data, PauseTurn: true, Reason: "Waiting for a signed artifact receipt from " + a.device}}
}

// Sign the complete request and observation together. Never accept a path,
// model text or a replacement result supplied by the party relaying the reply.
type observation struct {
	Request request `json:"request"`
	SHA256  string  `json:"sha256"`
	Bytes   int64   `json:"bytes"`
}
type receipt struct {
	Observation observation `json:"observation"`
	Signature   []byte      `json:"signature"`
}

func verify(key ed25519.PublicKey, req request, raw []byte) (observation, error) {
	var signed receipt
	invalid := errors.New("invalid or mismatched device receipt")
	if json.Unmarshal(raw, &signed) != nil {
		return observation{}, invalid
	}
	canonical, err := json.Marshal(signed)
	var compact bytes.Buffer
	if err != nil || json.Compact(&compact, raw) != nil || !bytes.Equal(compact.Bytes(), canonical) {
		return observation{}, invalid
	}
	o := signed.Observation
	if o.Request != req || o.Bytes < 0 || len(o.SHA256) != sha256.Size*2 {
		return observation{}, invalid
	}
	if _, err := hex.DecodeString(o.SHA256); err != nil {
		return observation{}, invalid
	}
	data, err := json.Marshal(o)
	if err != nil || !ed25519.Verify(key, data, signed.Signature) {
		return observation{}, invalid
	}
	return o, nil
}
func (a *artifact) VerifyDeviceReceipt(ctx context.Context, waitID string, metadata json.RawMessage, raw string) (string, error) {
	var req request
	if waitID == "" || json.Unmarshal(metadata, &req) != nil || req != a.request(ctx, waitID) {
		return "", errors.New("device request no longer matches this execution")
	}
	o, err := verify(a.public, req, []byte(raw))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Verified artifact on %s: SHA-256 %s, %d bytes.", req.Device, o.SHA256, o.Bytes), nil
}
