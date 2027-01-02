package rpcserver

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/extensions/device"
	"github.com/afterlune/lune/app/extensions/workspace"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type deviceProvider struct {
	calls    atomic.Int32
	verified atomic.Bool
}

func (*deviceProvider) Name() string { return "fixture" }
func (p *deviceProvider) CreateResponse(_ context.Context, r model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	switch p.calls.Add(1) {
	case 1:
		return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "measure", Name: device.ToolName, Arguments: "{}"}}}, nil
	default:
		raw, _ := json.Marshal(r.Input)
		p.verified.Store(bytes.Contains(raw, []byte(fmt.Sprintf("%x", sha256.Sum256([]byte("release bytes"))))) && !bytes.Contains(raw, []byte("signature")))
		return rpcTextResponse(), nil
	}
}
func (p *deviceProvider) StreamResponse(ctx context.Context, r model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	out, err := p.CreateResponse(ctx, r, profile)
	if err == nil && emit != nil {
		err = emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: out})
	}
	return out, err
}

func TestDeviceReceiptAcrossWSSAndRestart(t *testing.T) {
	ctx := t.Context()
	root, state, deviceState := t.TempDir(), t.TempDir(), t.TempDir()
	binding, err := workspace.FilesystemIdentity(root)
	if err != nil {
		t.Fatal(err)
	}
	public, secret, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var store *sqlite.Store
	provider := &deviceProvider{}
	token := rand.Text()
	open := func(key ed25519.PublicKey) (func() *testRPCClient, func()) {
		t.Helper()
		reg, err := device.Registration("station-B", root, key)
		if err != nil {
			t.Fatal(err)
		}
		db, err := sqlite.Open(ctx, state, sqlite.Options{})
		if err != nil {
			t.Fatal(err)
		}
		store = db
		host, err := core.New(core.Config{Workspace: root, WorkspaceIdentity: binding, StateDir: state, SessionStore: db.Session(), LeaseGuard: db,
			Tools: []tool.Registration{reg}, DurableRecovery: true,
			ModelConfig:    &model.Config{Providers: map[string]model.ProviderConfig{"fixture": {Protocol: "responses"}}, Profiles: map[string]model.ModelProfile{"fixture": {Provider: "fixture", Model: "offline"}}, DefaultProfile: "fixture"},
			ModelProviders: map[string]model.Provider{"fixture": provider},
		})
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := host.SetPermissionMode(core.PermissionWorkspace); err != nil {
			t.Fatal(err)
		}
		service, err := New(host, token)
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewTLSServer(service)
		stop := sync.OnceFunc(func() {
			server.Close()
			if err := service.Shutdown(context.Background()); err != nil {
				t.Error(err)
			}
			if err := host.Shutdown(context.Background()); err != nil {
				t.Error(err)
			}
			db.Close()
		})
		t.Cleanup(stop)
		return func() *testRPCClient {
			c := dialTestRPC(t, server.URL, token, server.Certificate())
			t.Cleanup(c.close)
			return c
		}, stop
	}
	connect, stop := open(public)
	a := connect()
	var saved struct{ ID string }
	decodeResult(t, a.call(t, "session.create", map[string]any{}), &saved)
	params := map[string]any{"sessionId": saved.ID}
	var sub core.TurnSubmission
	decodeResult(t, a.call(t, "turn.submit", map[string]any{"sessionId": saved.ID, "input": "Check the artifact", "submissionId": "check-1"}), &sub)
	pending := func(client *testRPCClient) core.PendingRequest {
		t.Helper()
		for end := time.Now().Add(6 * time.Second); time.Now().Before(end); {
			var items []core.PendingRequest
			decodeResult(t, client.call(t, "runtime.pending", params), &items)
			if len(items) == 1 {
				return items[0]
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("pending request not found", provider.calls.Load())
		return core.PendingRequest{}
	}
	approval := pending(a).Approval
	if approval == nil {
		t.Fatal("no approval")
	}
	a.close()
	c := connect()
	if next := pending(c).Approval; next == nil || next.ID != approval.ID {
		t.Fatal("approval lost during handoff")
	}
	var ok struct{ Resolved bool }
	decodeResult(t, c.call(t, "approval.resolve", map[string]any{"sessionId": saved.ID, "id": approval.ID, "decision": "allow_once"}), &ok)
	var wait *core.ExternalWaitInfo
	for end := time.Now().Add(6 * time.Second); time.Now().Before(end) && wait == nil; {
		wait = pending(c).ExternalWait
	}
	if wait == nil || wait.Kind != tool.DeviceReceiptKind || wait.ExecutionID != sub.ExecutionID || wait.ToolInvocationID == "" {
		t.Fatal("wrong suspension")
	}
	c.close()
	stop()
	artifact := filepath.Join(t.TempDir(), "local-release")
	if err := os.WriteFile(artifact, []byte("release bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	signed, err := device.Observe(bytes.NewReader(wait.Metadata), artifact, deviceState, secret)
	if err != nil {
		t.Fatal(err)
	}
	complete := func(client *testRPCClient, id, raw string) testRPCReply {
		return client.call(t, "externalWait.complete", map[string]any{"sessionId": saved.ID, "requestId": id, "output": raw})
	}
	connect, stop = open(other)
	wrong := connect()
	if complete(wrong, wait.ID, string(signed)).Error == nil {
		t.Fatal("changed device accepted the original receipt")
	}
	wrong.close()
	stop()
	connect, stop = open(public)
	defer stop()
	c = connect()
	defer c.close()
	restored := pending(c).ExternalWait
	if restored == nil || restored.ID != wait.ID || !bytes.Equal(restored.Metadata, wait.Metadata) {
		t.Fatal("offline request changed")
	}
	if complete(c, wait.ID, "manual result").Error == nil || complete(c, "stale", string(signed)).Error == nil {
		t.Fatal("accepted unverified completion")
	}
	for _, extra := range []map[string]any{{"error": "offline"}, {"modelOutput": "override"}} {
		extra["sessionId"], extra["requestId"], extra["output"] = saved.ID, wait.ID, string(signed)
		if c.call(t, "externalWait.complete", extra).Error == nil {
			t.Fatal("receipt mixed with unverified output")
		}
	}
	if provider.calls.Load() != 1 {
		t.Fatal("unverified receipt resumed the agent")
	}
	var result struct{ Completed bool }
	decodeResult(t, complete(c, wait.ID, string(signed)), &result)
	if !result.Completed {
		t.Fatal("no admission")
	}
	for end := time.Now().Add(6 * time.Second); time.Now().Before(end); {
		var v viewPage
		decodeResult(t, c.call(t, "session.view", params), &v)
		if v.LastResult != nil && v.LastResult.ExecutionID == sub.ExecutionID && v.LastResult.Status == core.TaskCompleted {
			if !provider.verified.Load() || provider.calls.Load() != 2 {
				t.Fatal("missing or duplicate observation")
			}
			events, err := store.Session().RuntimeEventsAfter(ctx, saved.ID, 0, 200)
			if err != nil {
				t.Fatal(err)
			}
			recorded := 0
			for _, e := range events {
				var evt core.Event
				if err := json.Unmarshal(e.Payload, &evt); err != nil {
					t.Fatal(err)
				}
				if evt.Kind == core.EventToolFinished && evt.Tool.InvocationID == wait.ToolInvocationID {
					if !bytes.Equal(evt.Tool.DeviceReceipt, signed) {
						t.Fatal("wrong durable receipt")
					}
					recorded++
				}
			}
			if recorded != 1 {
				t.Fatal("receipt count", recorded)
			}
			if complete(c, wait.ID, string(signed)).Error == nil {
				t.Fatal("accepted replay")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("execution did not complete", provider.calls.Load())
}
