package workbench

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/afterlune/lune/desktop/internal/testservice"
	"github.com/egoist/mygo/ui"
)

func fixtureReply(w http.ResponseWriter, id int, output client.Params) {
	w.Header().Set("Content-Type", "text/event-stream")
	if output["type"] == "message" {
		delta, _ := json.Marshal(client.Params{"type": "response.output_text.delta", "delta": output["content"].([]client.Params)[0]["text"]})
		fmt.Fprintf(w, "data: %s\n\n", delta)
	}
	b, _ := json.Marshal(client.Params{"type": "response.completed", "response": client.Params{
		"id": fmt.Sprintf("response-%d", id), "status": "completed", "output": []client.Params{output},
		"usage": client.Params{"input_tokens": 64, "output_tokens": 12},
	}})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
}
func toolReply(w http.ResponseWriter, id int, name string, args client.Params) {
	b, _ := json.Marshal(args)
	fixtureReply(w, id, client.Params{"type": "function_call", "call_id": fmt.Sprintf("tool-%d", id), "name": name, "arguments": string(b)})
}
func messageReply(w http.ResponseWriter, id int, text string) {
	fixtureReply(w, id, client.Params{"type": "message", "role": "assistant", "content": []client.Params{{"type": "output_text", "text": text}}})
}

func testerWindow(t *testing.T, svc testservice.Service) (*Window, *ui.Tester) {
	t.Helper()
	bundle := platform.Bundle{Core: svc.Core, PTY: svc.PTY}
	w := New(bundle, "test", svc.Workspace)
	tt := ui.NewTester(w.View, 1240, 840)
	t.Cleanup(func() { w.Close(); tt.Close() })
	return w, tt
}

func waitUI(t *testing.T, w *Window, tt *ui.Tester, condition func() bool) {
	t.Helper()
	until := time.Now().Add(6 * time.Second)
	for time.Now().Before(until) {
		tt.Advance(25 * time.Millisecond)
		if condition() {
			tt.Frame()
			return
		}
		time.Sleep(8 * time.Millisecond)
	}
	if v := w.view.Peek(); v != nil {
		t.Logf("snapshot status=%q queued=%d entries=%d pending=%d last=%s cursor=%d", v.State.Task.Status, len(v.State.Queue), len(v.Entries), len(v.Pending), v.LastResult.Status, v.Cursor)
		if w.peer != nil {
			if current, err := client.LoadView(t.Context(), w.peer, v.Session.ID, "", nil); err == nil {
				t.Logf("service status=%q queued=%d entries=%d pending=%d last=%s cursor=%d", current.State.Task.Status, len(current.State.Queue), len(current.Entries), len(current.Pending), current.LastResult.Status, current.Cursor)
			}
		}
	}
	t.Fatalf("condition not reached · %s / %s · %q", w.status.Peek(), w.notice.Peek(), tt.Texts())
}

func TestDesktopApprovalQuestionAndReconnect(t *testing.T) {
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(res http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		step := int(calls.Add(1))
		switch step {
		case 1:
			toolReply(res, step, "command", client.Params{"command": "echo fixture", "sandbox_permissions": "network", "justification": "Approval fixture"})
		case 2:
			toolReply(res, step, "ask_user", client.Params{"questions": []client.Params{{"id": "color", "question": "Select fixture color", "options": []client.Params{{"label": "cobalt"}, {"label": "green"}}}}})
		default:
			if !strings.Contains(string(raw), "cobalt") {
				t.Error("missing question response")
			}
			messageReply(res, step, "Confirmed")
		}
	}))
	t.Cleanup(provider.Close)
	svc := testservice.Start(t, provider.URL)
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, func() bool { return w.canSubmit() })
	if err := tt.Focus("Message"); err != nil {
		t.Fatal(err)
	}
	tt.Type("Test full workflow")
	tt.Key(0, ui.KeyEnter)
	click := func(name string) {
		t.Helper()
		waitUI(t, w, tt, func() bool { a, ok := tt.AccessByRole(ui.RoleButton, name); return ok && !a.Disabled })
		if err := tt.Click(name); err != nil {
			t.Fatal(err)
		}
	}
	waitUI(t, w, tt, func() bool {
		v := w.view.Peek()
		return v != nil && len(v.Pending) == 1 && v.Pending[0].Approval != nil
	})
	tasks, err := svc.Core.Tasks(t.Context())
	if err != nil || len(tasks) != 1 || tasks[0].Waiting != "Approval" || tasks[0].Occupied {
		t.Fatalf("missing approval task: %+v %v", tasks, err)
	}
	w.visitTask(tasks[0], "respond")
	waitUI(t, w, tt, func() bool { return w.dialog.Peek() != nil })
	click("Deny")
	waitUI(t, w, tt, func() bool {
		v := w.view.Peek()
		return v != nil && len(v.Pending) == 1 && v.Pending[0].UserQuestion != nil
	})
	tasks, err = svc.Core.Tasks(t.Context())
	if err != nil || len(tasks) != 1 || tasks[0].Waiting != "Question" {
		t.Fatalf("missing pending question: %+v %v", tasks, err)
	}
	click("Respond")
	click("cobalt")
	tt.Advance(500 * time.Millisecond)
	waitUI(t, w, tt, func() bool {
		v := w.view.Peek()
		return len(v.Pending) == 1 && v.Pending[0].UserQuestion != nil && v.Pending[0].UserQuestion.Draft != nil
	})
	if calls.Load() != 2 || w.dialog.Peek() == nil {
		t.Fatal("auto-save resumed the task or closed its form")
	}
	click("Save draft")
	waitUI(t, w, tt, func() bool { return w.dialog.Peek() == nil })
	before := w.peer
	before.Close()
	waitUI(t, w, tt, func() bool { return w.peer != nil && w.peer != before && w.ready.Peek() })
	click("Respond")
	click("Send answers")
	waitUI(t, w, tt, func() bool {
		v := w.view.Peek()
		return v != nil && v.LastResult.Status == "completed" && len(v.Pending) == 0
	})
	if calls.Load() != 3 || !strings.Contains(exportText(w.view.Peek()), "Confirmed") {
		t.Fatalf("incorrect final transcript after %d calls", calls.Load())
	}
}

func TestExplicitApprovalAndUnknownToolControls(t *testing.T) {
	for _, test := range []struct {
		name    string
		pending client.Pending
		missing string
		button  string
	}{
		{"confirmation", client.Pending{Approval: &client.Approval{ID: "a", Tool: "command", RequireExplicitConfirmation: true}}, "Allow same action this session", "Allow once"},
		{"unknown", client.Pending{ToolRecovery: &client.ToolRecovery{InvocationID: "i", Tool: "command"}}, "Retry tool", "Record result"},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := New(platform.Bundle{}, "test", "")
			defer w.Close()
			w.ready.Set(true)
			w.view.Set(&client.View{Pending: []client.Pending{test.pending}})
			tt := ui.NewTester(w.View, 1160, 780)
			defer tt.Close()
			tt.Frame()
			if err := tt.Click("Respond"); err != nil {
				t.Fatal(err)
			}
			tt.Advance(300 * time.Millisecond)
			if _, ok := tt.AccessByRole(ui.RoleButton, test.missing); ok {
				t.Fatal("unsafe action offered")
			}
			if a, ok := tt.AccessByRole(ui.RoleButton, test.button); !ok || !a.Disabled {
				t.Errorf("expected disabled %s: %q", test.button, tt.Texts())
			}
		})
	}
}

func TestQueueEditsAndPlanImplementation(t *testing.T) {
	var count atomic.Int32
	release := make(chan struct{})
	finished := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	provider := httptest.NewServer(http.HandlerFunc(func(res http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		step := int(count.Add(1))
		switch step {
		case 1:
			select {
			case <-release:
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Second):
				return
			}
			messageReply(res, step, "First response")
		case 2:
			if !strings.Contains(string(data), "revised prompt") {
				t.Error("queue edit lost")
			}
			messageReply(res, step, "Second response")
		case 3:
			messageReply(res, step, "<proposed_plan>\n1. Inspect files\n2. Run tests\n</proposed_plan>")
		case 4:
			messageReply(res, step, "Implemented")
			close(finished)
		default:
			t.Errorf("unexpected provider request %d", step)
		}
	}))
	t.Cleanup(provider.Close)
	svc := testservice.Start(t, provider.URL)
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, func() bool { return w.canSubmit() })
	send := func(text string) {
		t.Helper()
		w.input.Set(text)
		tt.Frame()
		w.send()
	}
	send("First turn")
	waitUI(t, w, tt, func() bool {
		return w.canSubmit() && w.view.Peek() != nil && w.view.Peek().State.Task.Status == "running" && count.Load() == 1
	})
	send("second turn")
	waitUI(t, w, tt, func() bool { return w.canSubmit() && len(w.view.Peek().Waiting()) == 1 })
	id := w.view.Peek().Waiting()[0]
	w.queue()
	tt.Advance(200 * time.Millisecond)
	w.editQueued(id)
	waitUI(t, w, tt, func() bool { return w.dialog.Peek() != nil && w.dialog.Peek().title == "Edit queued message" })
	if err := tt.Focus("Queued message"); err != nil {
		t.Fatal(err)
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("revised prompt")
	if err := tt.Click("Save"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { return w.dialog.Peek() == nil && !w.task.busy.Peek() })
	close(release)
	waitUI(t, w, tt, func() bool { return w.canSubmit() && count.Load() == 2 && !w.busy() })
	w.task.plan.Set(true)
	send("Plan the next step")
	waitUI(t, w, tt, func() bool {
		return count.Load() == 3 && w.view.Peek().CanImplement() && strings.Contains(exportText(w.view.Peek()), "proposed_plan")
	})
	original := w.selected.Peek()
	if err := tt.Click("New context"); err != nil {
		t.Fatal(err, tt.Texts())
	}
	waitUI(t, w, tt, func() bool {
		return w.selected.Peek() != original && w.view.Peek() != nil && w.view.Peek().LastResult.Status == "completed"
	})
	select {
	case <-finished:
	default:
		t.Fatal("no implementation result")
	}
	if w.task.plan.Peek() {
		t.Fatal("plan mode leaked into implementation")
	}
}

func TestPlanAndRecoveryRequirements(t *testing.T) {
	before, body, after := proposedPlan("Intro <proposed_plan>Inspect</proposed_plan> tail")
	if before != "Intro" || body != "Inspect" || after != "tail" {
		t.Fatal(before, body, after)
	}
	for _, s := range []string{"`<proposed_plan>example</proposed_plan>`", "<proposed_plan>…</proposed_plan>", "<proposed_plan>unfinished"} {
		if _, body, _ := proposedPlan(s); body != "" {
			t.Fatal(body)
		}
	}
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	w.ready.Set(true)
	v := &client.View{Pending: []client.Pending{{ModelRecovery: &client.Recovery{ExecutionID: "e", CallID: "c", Failure: client.Failure{
		Automatic: true, Mode: "auto", Category: "timeout", ServerUntil: time.Now().Add(time.Minute), RetryNotBefore: time.Now().Add(time.Minute),
	}}}}}
	v.State.Task.Status = "paused"
	w.view.Set(v)
	tt := ui.NewTester(w.View, 940, 630)
	defer tt.Close()
	tt.Frame()
	if retry, ok := tt.AccessByRole(ui.RoleButton, "Retry"); !ok || !retry.Disabled {
		t.Fatal("provider cooldown ignored")
	}
	if pause, ok := tt.AccessByRole(ui.RoleButton, "Pause recovery"); !ok || pause.Disabled {
		t.Fatal("cannot pause automatic retries")
	}
	w.ready.Set(false)
	tt.Frame()
	if b, ok := tt.AccessByRole(ui.RoleButton, "Pause recovery"); !ok || !b.Disabled {
		t.Fatal("recovery changes allowed on stale state")
	}
}

func TestDeviceReceiptControls(t *testing.T) {
	for _, mismatch := range []string{"", "session", "workspace", "invocation", "nonce"} {
		session := "selected"
		if mismatch == "session" {
			session = "other"
		}
		w := New(platform.Bundle{}, "test", "")
		w.ready.Set(true)
		w.selected.Set("selected")
		w.dir.Set("Remote host")
		w.target.binding = "workspace"
		if mismatch == "workspace" {
			w.target.binding = "other"
		}
		data, _ := json.Marshal(client.Params{"nonce": "n", "device": "station-B", "operation": "device_artifact_digest", "executionId": "e", "invocationId": "i", "sessionId": session, "keyId": "key", "workspaceBinding": "workspace"})
		wait := &client.Wait{ID: "req", WaitID: "n", ToolInvocationID: "i", Tool: "device_artifact_digest", Kind: "device_receipt", ExecutionID: "e", Metadata: data}
		if mismatch == "invocation" {
			wait.ToolInvocationID = "other"
		}
		if mismatch == "nonce" {
			wait.WaitID = "other"
		}
		w.view.Set(&client.View{Pending: []client.Pending{{ExternalWait: wait}}})
		tt := ui.NewTester(w.View, 1160, 780)
		tt.Frame()
		w.requests(w.pending(w.view.Peek()))
		tt.Advance(300 * time.Millisecond)
		if _, ok := tt.AccessByRole(ui.RoleButton, "Report error"); ok {
			t.Fatal("unverified result control exposed")
		}
		if _, ok := tt.AccessByRole(ui.RoleButton, "Record result"); ok {
			t.Fatal("plaintext control exposed")
		}
		verify, ok := tt.AccessByRole(ui.RoleButton, "Verify and resume")
		if mismatch == "" {
			if !ok || !verify.Disabled || !strings.Contains(strings.Join(tt.Texts(), " "), "station-B") {
				t.Fatal("missing device identity or enabled empty receipt")
			}
			if err := tt.Click("Copy device request"); err != nil {
				t.Fatal(err)
			}
			if w.ui.Clipboard().Text() != string(data) {
				t.Fatal("wrong request copied")
			}
		} else if ok {
			t.Fatal("wrong session offered completion")
		}
		tt.Close()
		w.Close()
	}
}
