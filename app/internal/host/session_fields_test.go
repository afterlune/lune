package core

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestPersistedSessionFields(t *testing.T) {
	snapshot := reflect.TypeFor[Session]()
	index := reflect.TypeFor[storage.SnapshotMetadata]()
	for name, key := range map[string]string{
		"Title": storage.FieldTitle, "Archived": storage.FieldArchived, "WorkspaceIdentity": storage.FieldWorkspaceIdentity, "Delegation": storage.FieldDelegation,
		"History": storage.FieldHistory, "ModelContext": storage.FieldModelContext, "ModelContextKey": storage.FieldModelContextKey, "AgentContext": storage.FieldAgentContext,
		"Analysis": storage.FieldAnalysis, "Settings": storage.FieldSettings, "Approvals": storage.FieldApprovals, "PathGrants": storage.FieldPathGrants,
		"UsageRequests": storage.FieldUsageRequests, "AgentUsage": storage.FieldAgentUsage, "TaskUsage": storage.FieldTaskUsage, "SessionUsage": storage.FieldSessionUsage,
	} {
		field, ok := snapshot.FieldByName(name)
		if !ok || strings.Split(field.Tag.Get("json"), ",")[0] != key {
			t.Errorf("session field %s must persist as %s", name, key)
		}
		if field, ok := index.FieldByName(name); ok && field.Tag.Get("json") != key {
			t.Errorf("index field %s must read %s", name, key)
		}
	}
}

func TestStoredTurnApprovalContract(t *testing.T) {
	for _, resume := range []bool{false, true} {
		request, err := json.Marshal(storedTurnRequest{Input: json.RawMessage(`{"resume":true}`), Resume: resume})
		if err != nil {
			t.Fatal(err)
		}
		queued := storage.QueuedTurn{Status: storage.QueuedTurnQueued, Request: request}
		if queued.AcceptsApproval() != resume {
			t.Fatalf("approval mismatch for resume=%t", resume)
		}
	}
}
