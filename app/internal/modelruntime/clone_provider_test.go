package modelruntime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/transport"
)

func TestCloneAndContextHelpers(t *testing.T) {
	in := model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageContentParts(
			model.InputText{Text: "hello"},
			model.InputImage{ImageURL: "https://example.com/a.png"},
		)},
		model.InputFunctionCall{CallID: "c1", Name: "read_file", Arguments: `{}`},
		model.InputFunctionCallOutput{CallID: "c1", Output: model.NewToolOutputParts(model.InputText{Text: "ok"})},
		model.UnknownInputItem{Raw: json.RawMessage(`{"type":"future"}`)},
	)
	clonedIn, err := CloneResponseInput(*in)
	if err != nil || len(clonedIn.Items) != 4 {
		t.Fatalf("CloneResponseInput = %#v, %v", clonedIn, err)
	}
	if _, err := CloneResponseInput(model.ResponseInput{Text: new("hi"), Items: in.Items}); err == nil {
		t.Fatal("expected error for invalid ResponseInput with both text and items")
	}

	resp := &model.ModelResponse{
		ID:     "r1",
		Status: "completed",
		Error:  &model.ResponseError{Code: "none", Message: "ok"},
		Output: []model.ResponseOutputItem{
			model.OutputMessage{ID: "m1", Role: "assistant", Content: []model.OutputContentPart{model.OutputText{Text: "hi"}}},
			model.OutputFunctionCall{ID: "fc1", CallID: "c1", Name: "inspect", Arguments: `{}`},
			model.OutputCompaction{ID: "cmp1", EncryptedContent: "enc"},
			model.UnknownOutputItem{Raw: json.RawMessage(`{"type":"x"}`)},
		},
	}
	clonedResp, err := CloneModelResponse(resp)
	if err != nil || clonedResp == nil || len(clonedResp.Output) != 4 {
		t.Fatalf("CloneModelResponse = %#v, %v", clonedResp, err)
	}

	ctx := model.WithAgentID(context.Background(), "agent-1")
	if model.AgentIDFromContext(ctx) != "agent-1" {
		t.Fatal("AgentIDFromContext mismatch")
	}
	ctx = WithRequestTrace(ctx, RequestTrace{ID: "req-1"})
	if tr := RequestTraceFromContext(ctx); tr.ID != "req-1" {
		t.Fatalf("RequestTraceFromContext = %#v", tr)
	}
	ctx = model.WithMediaSupport(ctx, model.MediaSupport{Audio: true})
	if !model.MediaFromContext(ctx).Audio {
		t.Fatal("missing audio support")
	}
	subagentPurpose := UsagePurpose("subagent")
	ctx = WithUsagePurpose(ctx, subagentPurpose)
	if UsagePurposeFromContext(ctx) != subagentPurpose {
		t.Fatal("UsagePurposeFromContext mismatch")
	}

	if !ToolPermissionWorkspaceRead.Valid() || ToolPermissionClass("bad").Valid() {
		t.Fatal("unexpected ToolPermissionClass.Valid")
	}
}

func TestProviderCatalogAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"r1","status":"completed","output":[]}`))
	}))
	defer srv.Close()

	cfg := Config{
		Providers: map[string]ProviderConfig{
			"deepseek": {Protocol: "responses", BaseURL: srv.URL, APIKey: "k1"},
		},
		Models: map[string]model.ModelProfile{
			"flash": {Provider: "deepseek", Model: "deepseek-chat"},
		},
		DefaultModel: "flash",
	}
	cat, err := NewProviderCatalog(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if cat.DefaultModel() != "flash" || cat.ParallelLimit() <= 0 {
		t.Fatalf("unexpected catalog defaults: %q %d", cat.DefaultModel(), cat.ParallelLimit())
	}
	if _, ok := cat.Profile("flash"); !ok {
		t.Fatal("expected flash profile")
	}
	if _, ok := cat.ProviderConfig("deepseek"); !ok {
		t.Fatal("expected deepseek provider config")
	}
	if len(cat.Profiles()) != 1 {
		t.Fatal("expected 1 profile")
	}
	client, err := cat.NewClient("flash")
	if err != nil {
		t.Fatal(err)
	}
	if client.ProfileID() != "flash" || client.ProviderName() != "deepseek" || client.ModelName() != "deepseek-chat" {
		t.Fatalf("unexpected client metadata: %q %q %q", client.ProfileID(), client.ProviderName(), client.ModelName())
	}

	if !modeltransport.IsContextWindowError(&model.RequestError{Category: model.ErrorContextWindow}) {
		t.Fatal("expected IsContextWindowError=true")
	}
	if modeltransport.IsContextWindowError(nil) {
		t.Fatal("expected IsContextWindowError(nil)=false")
	}
	if modeltransport.ResponseFailure(&model.ResponseError{Code: "bad", Message: "oops"}) == nil {
		t.Fatal("expected ResponseFailure error")
	}
}
