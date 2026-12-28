package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	"github.com/afterlune/lune/app/internal/host/model"
	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func TestModelContextKeyUsesSelectedProtocolAndEndpointCapability(t *testing.T) {
	responses := modelruntime.ContextKey("vendor", "same-model", modelruntime.ProviderConfig{
		Protocol: "responses", BaseURL: "https://gateway.test", ServerCompaction: true,
	})
	anthropic := modelruntime.ContextKey("vendor", "same-model", modelruntime.ProviderConfig{
		Protocol: "anthropic-messages", BaseURL: "https://gateway.test",
	})
	localResponses := modelruntime.ContextKey("vendor", "same-model", modelruntime.ProviderConfig{
		Protocol: "responses", BaseURL: "https://gateway.test",
	})
	if responses == anthropic || responses == localResponses || anthropic == localResponses {
		t.Fatalf("protocol/capability did not isolate contexts: %q %q %q", responses, anthropic, localResponses)
	}
}

func TestSessionConversationPersistsProviderContextAndClearsItOnHistoryEdit(t *testing.T) {
	stateDir := t.TempDir()
	store := storageMemory.NewSessionStore()
	var err error
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	client := &Core{workspace: "workspace", stateDir: stateDir, sessions: store, queue: sessionQueue{store: store}}
	saved, err := client.createLinkedSession(context.Background(), json.RawMessage(`[{"type":"message","role":"user","content":"hello"}]`), SessionSettings{ModelProfile: "main"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	transcript := model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("hello")})
	modelContext := model.NewResponseInputItems(model.UnknownInputItem{Raw: json.RawMessage(`{"type":"compaction","id":"cmp-1","encrypted_content":"opaque"}`)})
	if err := client.setSessionConversation(context.Background(), saved.ID, transcript, modelContext, "responses:openai:gpt-test", nil); err != nil {
		t.Fatalf("setSessionConversation: %v", err)
	}
	loaded, err := client.GetSession(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !contextengine.HasHistory(loaded.ModelContext) || loaded.ModelContextKey != "responses:openai:gpt-test" {
		t.Fatalf("provider context = %s key=%q", loaded.ModelContext, loaded.ModelContextKey)
	}
	if err := client.SetSessionHistory(context.Background(), saved.ID, json.RawMessage(`[]`)); err != nil {
		t.Fatalf("SetSessionHistory: %v", err)
	}
	loaded, err = client.GetSession(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if contextengine.HasHistory(loaded.ModelContext) || loaded.ModelContextKey != "" {
		t.Fatalf("history edit retained stale provider context: %s key=%q", loaded.ModelContext, loaded.ModelContextKey)
	}
}

func TestSessionConversationDoesNotDuplicateUncompactedContext(t *testing.T) {
	store := storageMemory.NewSessionStore()
	var err error
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	client := &Core{workspace: "workspace", sessions: store, queue: sessionQueue{store: store}}
	saved, err := client.createLinkedSession(context.Background(), json.RawMessage(`null`), SessionSettings{ModelProfile: "main"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	conversation := model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("look at this image")},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageContentParts(
			model.InputImage{ImageURL: "data:image/png;base64," + strings.Repeat("a", 64)},
		)},
	)
	if err := client.setSessionConversation(context.Background(), saved.ID, conversation, conversation, "same-context-key", nil); err != nil {
		t.Fatalf("setSessionConversation: %v", err)
	}
	loaded, err := client.GetSession(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if contextengine.HasHistory(loaded.ModelContext) || loaded.ModelContextKey != "" {
		t.Fatalf("identical context was stored twice: model_context=%s key=%q", loaded.ModelContext, loaded.ModelContextKey)
	}
	if !strings.Contains(string(loaded.History), "data:image/png;base64,") {
		t.Fatalf("canonical history lost image data: %s", loaded.History)
	}
}
