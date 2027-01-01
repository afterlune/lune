package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func openTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return store, path
}

func TestListPageReturnsNewestNonArchivedSessions(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := context.Background()
	records := []Snapshot{
		{ID: "old", Workspace: "workspace", UpdatedAt: time.Unix(1, 0), Data: json.RawMessage(`{"title":"old","archived":false}`)},
		{ID: "middle", Workspace: "workspace", UpdatedAt: time.Unix(2, 0), Data: json.RawMessage(`{"title":"middle","archived":false}`)},
		{ID: "archived", Workspace: "workspace", UpdatedAt: time.Unix(3, 0), Data: json.RawMessage(`{"title":"archived","archived":true}`)},
		{ID: "new", Workspace: "workspace", UpdatedAt: time.Unix(4, 0), Data: json.RawMessage(`{"title":"new","archived":false}`)},
	}
	for _, record := range records {
		if err := store.Create(ctx, record); err != nil {
			t.Fatalf("Save(%s): %v", record.ID, err)
		}
	}

	first, err := store.ListPage(ctx, "workspace", 0, 2, false)
	if err != nil {
		t.Fatalf("ListPage first page: %v", err)
	}
	second, err := store.ListPage(ctx, "workspace", 2, 2, false)
	if err != nil {
		t.Fatalf("ListPage second page: %v", err)
	}
	got := []string{first[0].ID, first[1].ID, second[0].ID}
	want := []string{"new", "middle", "old"}
	if len(first) != 2 || len(second) != 1 || strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("ListPage results = %v + %v, want %v", first, second, want)
	}
}

func TestListIndexReturnsAllMetadataWithoutTranscriptLimit(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := context.Background()
	for i := range 501 {
		data, err := json.Marshal(struct {
			Title    string `json:"title"`
			Archived bool   `json:"archived"`
			History  string `json:"history"`
		}{Title: fmt.Sprintf("title-%03d", i), Archived: i%2 == 0, History: strings.Repeat("history ", 100)})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Create(ctx, Snapshot{
			ID: fmt.Sprintf("session-%03d", i), Workspace: "workspace",
			UpdatedAt: time.Unix(int64(i+1), 0), Data: data,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Create(ctx, Snapshot{
		ID: "other-workspace", Workspace: "other", UpdatedAt: time.Unix(999, 0),
		Data: json.RawMessage(`{"title":"other","archived":false}`),
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"tie-a", "tie-b"} {
		data, err := json.Marshal(struct {
			Title string `json:"title"`
		}{Title: id})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Create(ctx, Snapshot{ID: id, Workspace: "workspace", UpdatedAt: time.Unix(502, 0), Data: data}); err != nil {
			t.Fatal(err)
		}
	}

	all, err := store.ListIndex(ctx, "workspace", true)
	if err != nil {
		t.Fatalf("ListIndex including archived: %v", err)
	}
	if len(all) != 503 {
		t.Fatalf("ListIndex returned %d entries, want 503", len(all))
	}
	if all[0].ID != "tie-b" || all[1].ID != "tie-a" {
		t.Fatalf("equal-time entries were not ordered by ID: %+v", all[:2])
	}
	if all[2].ID != "session-500" || all[2].Title != "title-500" || !all[2].Archived || !all[2].UpdatedAt.Equal(time.Unix(501, 0)) {
		t.Fatalf("newest session metadata = %+v", all[2])
	}
	if all[len(all)-1].ID != "session-000" || all[len(all)-1].Title != "title-000" || !all[len(all)-1].Archived {
		t.Fatalf("oldest metadata = %+v", all[len(all)-1])
	}

	active, err := store.ListIndex(ctx, "workspace", false)
	if err != nil {
		t.Fatalf("ListIndex excluding archived: %v", err)
	}
	if len(active) != 252 {
		t.Fatalf("ListIndex returned %d active entries, want 252", len(active))
	}
	for _, entry := range active {
		if entry.Archived {
			t.Fatalf("archived entry returned in active index: %+v", entry)
		}
	}
}

func TestOpenUpgradesSessionDatabase22(t *testing.T) {
	store, path := openTestStore(t)
	ctx := t.Context()
	if err := store.Create(ctx, Snapshot{ID: "s", Workspace: "w", Data: json.RawMessage(`{"history":["keep"]}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		ALTER TABLE tool_invocations DROP COLUMN target_fingerprint;
		ALTER TABLE tool_invocations DROP COLUMN retry_allowed;
		INSERT INTO tool_invocations
		(run_id, invocation_id, session_id, execution_id, agent_id, call_id, name, arguments, status, output, updated_at)
		VALUES ('r','i','s','e','lead','call','command','{}','completed','{"output":"done"}',1),
		       ('r','j','s','e','lead','pending','command','{}','running',NULL,2);
		PRAGMA user_version = 22;`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var version int
		if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != currentSchemaVersion {
			t.Fatalf("version = %d, err = %v", version, err)
		}
		saved, err := db.Get(ctx, "s", "w")
		if err != nil || !strings.Contains(string(saved.Data), `"keep"`) {
			t.Fatalf("lost history: %v", err)
		}
		prior, created, err := db.StartToolInvocation(ctx, ToolInvocation{
			RunID: "r", InvocationID: "i", SessionID: "s", ExecutionID: "e", AgentID: "lead",
			CallID: "call", Name: "command", Arguments: json.RawMessage(`{}`), TargetFingerprint: "new", RetryAllowed: true,
		})
		if err != nil || created || prior.Status != ToolInvocationCompleted || string(prior.Output) != `{"output":"done"}` || prior.RetryAllowed || prior.TargetFingerprint != "" {
			t.Fatalf("lost original receipt: %+v, err = %v", prior, err)
		}
		pending, err := db.PendingToolInvocations(ctx, "s", "e")
		if err != nil || len(pending) != 1 || pending[0].Status != ToolInvocationRunning || pending[0].RetryAllowed || pending[0].TargetFingerprint != "" {
			t.Fatalf("changed pending invocation: %+v, err = %v", pending, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSessionDatabase22UpgradeRollsBackOnFailure(t *testing.T) {
	store, _ := openTestStore(t)
	// Leave the second column in place so the second ALTER fails.
	if _, err := store.db.Exec("ALTER TABLE tool_invocations DROP COLUMN target_fingerprint; PRAGMA user_version = 22"); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenWithDB(store.db); err == nil {
		t.Fatal("expected upgrade to fail")
	}
	var version, added int
	if err := store.db.QueryRow(`SELECT user_version, (SELECT count(*) FROM pragma_table_info('tool_invocations') WHERE name='target_fingerprint') FROM pragma_user_version`).Scan(&version, &added); err != nil || version != 22 || added != 0 {
		t.Fatalf("partial upgrade: version=%d, added=%d, err=%v", version, added, err)
	}
}

func TestOpenRejectsUnsupportedSchemaVersion(t *testing.T) {
	for _, version := range []int{15, 18, 99} {
		path := filepath.Join(t.TempDir(), fmt.Sprintf("sessions-v%d.db", version))
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, version)); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(path); err == nil {
			t.Fatalf("Open accepted unsupported schema version %d", version)
		}
	}
}

func TestFieldUpdatesPreserveSessionMetadata(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := context.Background()
	first := Snapshot{ID: "one", Workspace: "workspace", Data: json.RawMessage(`{"history":["first"],"title":"Keep me","archived":true,"settings":{"model_profile":"main"}}`)}
	if err := store.Create(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := store.ModifySettings(ctx, "one", "workspace", replaceTestSettings(json.RawMessage(`{"model_profile":"review"}`))); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateHistory(ctx, "one", "workspace", json.RawMessage(`["second"]`)); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateTitle(ctx, "one", "workspace", "Renamed"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetArchived(ctx, "one", "workspace", false); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Get(ctx, "one", "workspace")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		History  []string `json:"history"`
		Title    string   `json:"title"`
		Archived bool     `json:"archived"`
		Settings struct {
			ModelProfile string `json:"model_profile"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(snapshot.Data, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.History) != 1 || got.History[0] != "second" || got.Title != "Renamed" || got.Archived || got.Settings.ModelProfile != "review" {
		t.Fatalf("session after updates = %#v", got)
	}
	if err := store.UpdateTitle(ctx, "missing", "workspace", "title"); err == nil {
		t.Fatal("UpdateTitle succeeded for a missing session")
	}
}

func TestUpdateConversationAtomicallySavesTranscriptAndProviderContext(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := context.Background()
	if err := store.Create(ctx, Snapshot{ID: "session", Workspace: "workspace", Data: json.RawMessage(`{"history":[],"model_context":["old"],"model_context_key":"old-key","title":"keep"}`)}); err != nil {
		t.Fatal(err)
	}
	transcript := json.RawMessage(`[{"type":"message","role":"user","content":"visible"}]`)
	modelContext := json.RawMessage(`[{"type":"compaction","encrypted_content":"opaque"}]`)
	if err := store.UpdateConversation(ctx, "session", "workspace", transcript, modelContext, "responses:openai:gpt-test", json.RawMessage(`{"categories":["files"],"host_context":"private-context"}`)); err != nil {
		t.Fatalf("UpdateConversation: %v", err)
	}
	snapshot, err := store.Get(ctx, "session", "workspace")
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		History         json.RawMessage `json:"history"`
		ModelContext    json.RawMessage `json:"model_context"`
		ModelContextKey string          `json:"model_context_key"`
		AgentContext    json.RawMessage `json:"agent_context"`
		Title           string          `json:"title"`
	}
	if err := json.Unmarshal(snapshot.Data, &saved); err != nil {
		t.Fatal(err)
	}
	if string(saved.History) != string(transcript) || string(saved.ModelContext) != string(modelContext) || saved.ModelContextKey != "responses:openai:gpt-test" || saved.Title != "keep" || !strings.Contains(string(saved.AgentContext), "private-context") {
		t.Fatalf("saved conversation = %#v", saved)
	}
	if err := store.UpdateHistory(ctx, "session", "workspace", json.RawMessage(`[]`)); err != nil {
		t.Fatalf("UpdateHistory: %v", err)
	}
	snapshot, err = store.Get(ctx, "session", "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(snapshot.Data), "opaque") || strings.Contains(string(snapshot.Data), "responses:openai") || strings.Contains(string(snapshot.Data), "private-context") {
		t.Fatalf("replacing canonical history retained stale provider context: %s", snapshot.Data)
	}
}

func TestCompleteQueuedTurnAtomicallyPersistsConversationResultAndEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := store.Create(ctx, Snapshot{ID: "session", Workspace: "workspace", Data: json.RawMessage(`{"history":null}`)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.EnqueueTurn(ctx, QueuedTurn{
		SessionID: "session", QueueID: "queue", ExecutionID: "execution", Request: json.RawMessage(`{"input":"hello"}`),
	}, json.RawMessage(`{"kind":"task_queued"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER reject_terminal_event BEFORE INSERT ON runtime_events
		WHEN json_extract(CAST(NEW.payload AS TEXT), '$.kind') = 'task_finished'
		BEGIN SELECT RAISE(ABORT, 'reject terminal event'); END`); err != nil {
		t.Fatal(err)
	}
	history := json.RawMessage(`{"items":[{"role":"assistant","text":"done"}]}`)
	response := json.RawMessage(`{"id":"response-1","output":[]}`)
	event := json.RawMessage(`{"kind":"task_finished","status":"completed"}`)
	if _, err := store.CompleteQueuedTurn(ctx, storage.TurnCompletion{
		SessionID:    "session",
		QueueID:      "queue",
		ExecutionID:  "execution",
		Status:       "completed",
		Response:     response,
		History:      history,
		ModelContext: history,
		ContextKey:   "context-key",
		Event:        event,
		AgentContext: json.RawMessage(`{"categories":["files"]}`),
	}); err == nil {
		t.Fatal("CompleteQueuedTurn succeeded despite a rejected terminal event")
	}
	snapshot, err := store.Get(ctx, "session", "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if string(snapshot.Data) != `{"history":null}` {
		t.Fatalf("session changed despite rolled back completion: %s", snapshot.Data)
	}
	queued, err := store.QueuedTurns(ctx, "session")
	if err != nil || len(queued) != 1 {
		t.Fatalf("queue after rollback = %#v, error=%v", queued, err)
	}
	if _, found, err := store.TurnResult(ctx, "session", "execution"); err != nil || found {
		t.Fatalf("result after rollback found=%t, error=%v", found, err)
	}
	if _, err := store.db.Exec(`DROP TRIGGER reject_terminal_event`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteQueuedTurn(ctx, storage.TurnCompletion{
		SessionID:    "session",
		QueueID:      "queue",
		ExecutionID:  "execution",
		Status:       "completed",
		Response:     response,
		History:      history,
		ModelContext: history,
		ContextKey:   "context-key",
		Event:        event,
		AgentContext: json.RawMessage(`{"categories":["files"]}`),
	}); err != nil {
		t.Fatalf("CompleteQueuedTurn: %v", err)
	}
	stored, found, err := store.TurnResult(ctx, "session", "execution")
	if err != nil || !found || stored.Status != "completed" || string(stored.Response) != string(response) {
		t.Fatalf("turn result = %#v found=%t error=%v", stored, found, err)
	}
	queued, err = store.QueuedTurns(ctx, "session")
	if err != nil || len(queued) != 0 {
		t.Fatalf("queue after completion = %#v, error=%v", queued, err)
	}
	snapshot, err = store.Get(ctx, "session", "workspace")
	if err != nil || !strings.Contains(string(snapshot.Data), `"text":"done"`) {
		t.Fatalf("completed conversation = %s, error=%v", snapshot.Data, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer reopened.Close()
	stored, found, err = reopened.TurnResult(ctx, "session", "execution")
	if err != nil || !found || string(stored.Response) != string(response) {
		t.Fatalf("reopened turn result = %#v found=%t error=%v", stored, found, err)
	}
	// A repeated worker completion must not overwrite the committed result or
	// conversation even though the result upsert precedes queue removal in SQL.
	if _, err := reopened.CompleteQueuedTurn(ctx, storage.TurnCompletion{
		SessionID:   "session",
		QueueID:     "queue",
		ExecutionID: "execution",
		Status:      "failed",
		History:     json.RawMessage(`["wrong"]`),
		Event:       event,
	}); err == nil {
		t.Fatal("duplicate completion accepted without queue ownership")
	}
	stable, found, err := reopened.TurnResult(ctx, "session", "execution")
	if err != nil || !found || stable.Status != "completed" || string(stable.Response) != string(response) {
		t.Fatalf("duplicate completion changed durable result: %+v,%v", stable, err)
	}
	snapshot, err = reopened.Get(ctx, "session", "workspace")
	if err != nil || !strings.Contains(string(snapshot.Data), `"text":"done"`) {
		t.Fatalf("duplicate completion changed history: %+v,%v", snapshot, err)
	}
	if deleted, err := reopened.Delete(ctx, "workspace", storage.SessionDeletion{ID: "session"}); err != nil || !deleted {
		t.Fatalf("delete session = %t, error=%v", deleted, err)
	}
	if _, found, err := reopened.TurnResult(ctx, "session", "execution"); err != nil || found {
		t.Fatalf("result after session deletion found=%t, error=%v", found, err)
	}
}

func TestReplaceDataIfUnchangedPreservesTimestampAndRejectsStalePayload(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := context.Background()
	updatedAt := time.Unix(123, 456)
	oldData := json.RawMessage(`{"history":["old"],"title":"thread","archived":false}`)
	newData := json.RawMessage(`{"data_version":1,"history":["old"],"title":"thread","archived":false}`)
	if err := store.Create(ctx, Snapshot{ID: "one", Workspace: "workspace", UpdatedAt: updatedAt, Data: oldData}); err != nil {
		t.Fatal(err)
	}
	updated, err := store.ReplaceDataIfUnchanged(ctx, "one", "workspace", json.RawMessage(`{"history":[]}`), newData)
	if err != nil || updated {
		t.Fatalf("stale replacement updated=%v, error=%v; want unchanged", updated, err)
	}
	updated, err = store.ReplaceDataIfUnchanged(ctx, "one", "workspace", oldData, newData)
	if err != nil || !updated {
		t.Fatalf("matching replacement updated=%v, error=%v; want updated", updated, err)
	}
	snapshot, err := store.Get(ctx, "one", "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if string(snapshot.Data) != string(newData) || !snapshot.UpdatedAt.Equal(updatedAt) {
		t.Fatalf("snapshot after replacement = %#v, want data version update without timestamp change", snapshot)
	}
}

func TestLatestAndListFilterArchivedBeforeLimit(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := context.Background()
	for _, snapshot := range []Snapshot{
		{ID: "active-old", Workspace: "workspace", UpdatedAt: time.Unix(1, 0), Data: json.RawMessage(`{"title":"old","archived":false}`)},
		{ID: "archived-new", Workspace: "workspace", UpdatedAt: time.Unix(3, 0), Data: json.RawMessage(`{"title":"hidden","archived":true}`)},
		{ID: "active-new", Workspace: "workspace", UpdatedAt: time.Unix(2, 0), Data: json.RawMessage(`{"title":"new","archived":false}`)},
		{ID: "other-workspace", Workspace: "other", UpdatedAt: time.Unix(4, 0), Data: json.RawMessage(`{"archived":false}`)},
	} {
		if err := store.Create(ctx, snapshot); err != nil {
			t.Fatal(err)
		}
	}
	latest, err := store.Latest(ctx, "workspace")
	if err != nil || latest == nil || latest.ID != "active-new" {
		t.Fatalf("Latest = %#v, %v; want active-new", latest, err)
	}
	active, err := store.List(ctx, "workspace", 1, false)
	if err != nil || len(active) != 1 || active[0].ID != "active-new" {
		t.Fatalf("List active = %#v, %v; want active-new despite limit 1", active, err)
	}
	all, err := store.List(ctx, "workspace", 10, true)
	if err != nil || len(all) != 3 || all[0].ID != "archived-new" {
		t.Fatalf("List including archived = %#v, %v", all, err)
	}
}

func TestDeleteIsWorkspaceScopedAndIdempotent(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := context.Background()
	if err := store.Create(ctx, Snapshot{ID: "one", Workspace: "workspace", Data: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	deleted, err := store.Delete(ctx, "other", storage.SessionDeletion{ID: "one"})
	if err != nil || deleted {
		t.Fatalf("cross-workspace Delete = %v, %v", deleted, err)
	}
	deleted, err = store.Delete(ctx, "workspace", storage.SessionDeletion{ID: "one"})
	if err != nil || !deleted {
		t.Fatalf("Delete = %v, %v", deleted, err)
	}
	deleted, err = store.Delete(ctx, "workspace", storage.SessionDeletion{ID: "one"})
	if err != nil || deleted {
		t.Fatalf("repeat Delete = %v, %v", deleted, err)
	}
}

func TestUsageMutationPreservesCurrentConversation(t *testing.T) {
	for _, clearContext := range []bool{false, true} {
		t.Run(fmt.Sprintf("clear_context_%t", clearContext), func(t *testing.T) {
			store, _ := openTestStore(t)
			stale := Snapshot{ID: "session", Workspace: "workspace", Data: json.RawMessage(`{"history":["old"],"model_context":["old context"],"model_context_key":"old-key","agent_context":{"categories":["old"]},"settings":{"model_profile":"main"},"session_usage":{"requests":1}}`)}
			if err := store.Create(t.Context(), stale); err != nil {
				t.Fatal(err)
			}
			history := json.RawMessage(`["new history"]`)
			modelContext := json.RawMessage(`[{"type":"compaction","encrypted_content":"new opaque state"}]`)
			agentContext := json.RawMessage(`{"categories":["new"],"host_context":"new host state"}`)
			key := "new-key"
			if clearContext {
				modelContext = json.RawMessage(`null`)
				agentContext = json.RawMessage(`null`)
				key = ""
			}
			if err := store.UpdateConversation(t.Context(), stale.ID, stale.Workspace, history, modelContext, key, agentContext); err != nil {
				t.Fatal(err)
			}
			var update map[string]any
			if err := json.Unmarshal(stale.Data, &update); err != nil {
				t.Fatal(err)
			}
			update["settings"] = map[string]any{"model_profile": "review"}
			update["session_usage"] = map[string]any{"requests": 2}
			stale.Data, _ = json.Marshal(update)
			if err := store.modifyFields(t.Context(), stale.ID, stale.Workspace, usageFields, func(json.RawMessage) (json.RawMessage, error) { return stale.Data, nil }); err != nil {
				t.Fatal(err)
			}
			if err := store.ModifySettings(t.Context(), stale.ID, stale.Workspace, replaceTestSettings(json.RawMessage(`{"model_profile":"review"}`))); err != nil {
				t.Fatal(err)
			}
			latest, err := store.Get(t.Context(), stale.ID, stale.Workspace)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(latest.Data, &got); err != nil {
				t.Fatal(err)
			}
			for field, want := range map[string]json.RawMessage{"history": history, "model_context": modelContext, "agent_context": agentContext, "model_context_key": mustJSON(t, key)} {
				if string(got[field]) != string(want) {
					t.Errorf("%s=%s, want %s", field, got[field], want)
				}
			}
			if !strings.Contains(string(got["settings"]), "review") || !strings.Contains(string(got["session_usage"]), "2") {
				t.Fatalf("snapshot fields were not updated: %s", latest.Data)
			}
		})
	}
}

func mustJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestFieldMutationPreservesJSONScalarConversationFields(t *testing.T) {
	for _, value := range []json.RawMessage{json.RawMessage(`"text"`), json.RawMessage(`true`), json.RawMessage(`7`), json.RawMessage(`null`)} {
		t.Run(string(value), func(t *testing.T) {
			store, _ := openTestStore(t)
			payload := mustJSON(t, map[string]json.RawMessage{"history": value, "model_context": value, "agent_context": value})
			snapshot := Snapshot{ID: "session", Workspace: "workspace", Data: payload}
			if err := store.Create(t.Context(), snapshot); err != nil {
				t.Fatal(err)
			}
			snapshot.Data = json.RawMessage(`{"history":[],"session_usage":{"requests":2}}`)
			if err := store.modifyFields(t.Context(), snapshot.ID, snapshot.Workspace, usageFields, func(json.RawMessage) (json.RawMessage, error) { return snapshot.Data, nil }); err != nil {
				t.Fatal(err)
			}
			latest, err := store.Get(t.Context(), snapshot.ID, snapshot.Workspace)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(latest.Data, &got); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"history", "model_context", "agent_context"} {
				if string(got[field]) != string(value) {
					t.Errorf("%s changed from %s to %s", field, value, got[field])
				}
			}
		})
	}
}

func TestReadAllIndexReturnsSessionsWithWorkspace(t *testing.T) {
	store, path := openTestStore(t)
	ctx := context.Background()
	if err := store.Create(ctx, Snapshot{
		ID: "s1", Workspace: "/real/ws-a", UpdatedAt: time.Unix(10, 0),
		Data: json.RawMessage(`{"title":"Active A","archived":false}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(ctx, Snapshot{
		ID: "s2", Workspace: "/real/ws-b", UpdatedAt: time.Unix(20, 0),
		Data: json.RawMessage(`{"title":"Active B","archived":false}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(ctx, Snapshot{
		ID: "s3", Workspace: "/real/ws-a", UpdatedAt: time.Unix(30, 0),
		Data: json.RawMessage(`{"title":"Archived","archived":true}`),
	}); err != nil {
		t.Fatal(err)
	}
	entries, err := ReadAllIndex(ctx, path)
	if err != nil {
		t.Fatalf("ReadAllIndex: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("ReadAllIndex returned %d entries, want 2: %+v", len(entries), entries)
	}
	if entries[0].ID != "s2" || entries[0].Workspace != "/real/ws-b" || entries[0].Title != "Active B" {
		t.Fatalf("entry[0] = %+v", entries[0])
	}
	if entries[1].ID != "s1" || entries[1].Workspace != "/real/ws-a" || entries[1].Title != "Active A" {
		t.Fatalf("entry[1] = %+v", entries[1])
	}
}
