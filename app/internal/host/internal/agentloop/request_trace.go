package agentloop

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func requestFingerprint(value any) string {
	data, _ := json.Marshal(value)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16])
}

func traceRequest(state State, request model.ModelRequest, id, mode string) modelruntime.RequestTrace {
	var items []model.InputItem
	if request.Input != nil {
		items = request.Input.Items
	}
	trace := modelruntime.RequestTrace{
		ID: id, Provider: state.Provider, Mode: mode, Model: request.Model, Protocol: state.Protocol,
		Binding: state.ModelContextKey, Reasoning: requestFingerprint(request.Reasoning),
		Instructions: requestFingerprint(request.Instructions), Tools: requestFingerprint(request.Tools),
		History: requestFingerprint(request.Input), Items: len(items), Context: requestFingerprint(state.HostContext),
	}
	previous := state.LastRequest
	if previous.ID == "" {
		trace.Changes = append(trace.Changes, "first_request")
		return trace
	}
	if trace.Instructions != previous.Instructions {
		trace.Changes = append(trace.Changes, "instructions_changed")
	}
	if trace.Tools != previous.Tools {
		trace.Changes = append(trace.Changes, "tools_changed")
	}
	if trace.Mode != previous.Mode {
		trace.Changes = append(trace.Changes, "permissions_changed")
	}
	if trace.Provider != previous.Provider || trace.Model != previous.Model || trace.Protocol != previous.Protocol {
		trace.Changes = append(trace.Changes, "model_changed")
	}
	if trace.Binding != previous.Binding {
		trace.Changes = append(trace.Changes, "binding_changed")
	}
	if trace.Reasoning != previous.Reasoning {
		trace.Changes = append(trace.Changes, "reasoning_changed")
	}
	if trace.Context != previous.Context {
		trace.Changes = append(trace.Changes, "context_updated")
	}
	if trace.History != previous.History && (previous.Items < 0 || previous.Items >= trace.Items || requestFingerprint(model.NewResponseInputItems(items[:previous.Items]...)) != previous.History) {
		trace.Changes = append(trace.Changes, "history_rebuilt")
	}
	return trace
}
