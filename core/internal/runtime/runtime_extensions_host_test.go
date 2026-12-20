package runtime

import (
	"context"
	"encoding/json"
	"testing"

	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
)

func TestCoreAcceptsHostProviderAndRegisteredTool(t *testing.T) {
	hostTool := &hostEchoTool{}
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		hostToolCallResponse("select-host", "select_tool_category", `{"category":"host"}`),
		hostToolCallResponse("host-call", "host_echo", `{}`),
		hostTextResponse("finished"),
	}}
	client := newProgrammaticCore(t, provider, publictool.Registration{
		Tool: hostTool,
		Metadata: publictool.Metadata{
			Category:        publictool.Category{Name: "host", Description: "Host supplied tools."},
			PermissionClass: publictool.PermissionWorkspaceRead, ReadOnly: true,
		},
	})
	session, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	eventStream := subscribeTestEvents(t, client, session.ID)
	input, err := NewTaskInput("use the host tool")
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.RunTask(context.Background(), TaskRequest{SessionID: session.ID, Input: input})
	if err != nil {
		t.Fatalf("RunTask: %v", err)
	}
	var events []Event
	for {
		event := <-eventStream
		events = append(events, event)
		if event.Kind == EventTaskFinished {
			break
		}
	}
	var result publicmodel.ModelResponse
	if err := json.Unmarshal(response.Response, &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(result.Output) != 1 {
		t.Fatalf("response output = %#v", result.Output)
	}
	hostTool.mu.Lock()
	calls, invocationID := hostTool.calls, hostTool.invocationID
	hostTool.mu.Unlock()
	if calls != 1 || invocationID == "" {
		t.Fatalf("host tool calls=%d invocationID=%q", calls, invocationID)
	}
	state, ok := client.StateForSession(session.ID)
	if !ok || state.Status != TaskCompleted {
		t.Fatalf("session task state = %#v, found=%v", state, ok)
	}
	var started, finished bool
	for _, event := range events {
		if event.SessionID != session.ID {
			continue
		}
		if event.Kind == EventToolStarted && event.Tool.ID == "host-call" && event.Tool.InvocationID == invocationID {
			started = true
		}
		if event.Kind == EventToolFinished && event.Tool.ID == "host-call" && event.Tool.InvocationID == invocationID {
			finished = true
		}
	}
	if !started || !finished {
		t.Fatalf("host tool lifecycle events started=%v finished=%v", started, finished)
	}
}

func newLegacyTestCore(config Config) (*Core, error) {
	return New(testProtocolConfig(config))
}
