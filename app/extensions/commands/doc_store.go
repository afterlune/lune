package commands

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// DocumentNamespace is the DocumentStore namespace used to persist command records.
const DocumentNamespace = "lune.command"

// DocumentStoreAdapter backs commands.Store with storage.DocumentStore so
// command records do not require a dedicated database table.
type DocumentStoreAdapter struct {
	docs      storage.DocumentStore
	sessionID string
}

// NewDocumentStore wraps a storage.DocumentStore for command persistence.
// If sessionID is non-empty, ListCommands/GetCommand default to that session.
func NewDocumentStore(docs storage.DocumentStore, defaultSessionID string) *DocumentStoreAdapter {
	return &DocumentStoreAdapter{docs: docs, sessionID: defaultSessionID}
}

func commandKey(id string) string { return id }

func (a *DocumentStoreAdapter) SaveCommand(ctx context.Context, record Record) error {
	if a == nil || a.docs == nil {
		return errors.New("command document store is unavailable")
	}
	sid := record.Info.SessionID
	if sid == "" {
		sid = a.sessionID
	}
	if sid == "" || strings.TrimSpace(record.Info.ID) == "" {
		return errors.New("command session ID and ID are required")
	}
	payload, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, _, err = a.docs.MutateDocument(ctx, sid, DocumentNamespace, commandKey(record.Info.ID), "", func(current *storage.Document) (*storage.Document, error) {
		version := int64(1)
		if current != nil {
			version = current.Version + 1
		}
		return &storage.Document{
			SessionID: sid,
			Namespace: DocumentNamespace,
			Key:       commandKey(record.Info.ID),
			Version:   version,
			Data:      payload,
		}, nil
	}, nil)
	return err
}

func (a *DocumentStoreAdapter) GetCommand(ctx context.Context, sessionID, id string) (Record, error) {
	if a == nil || a.docs == nil {
		return Record{}, errors.New("command document store is unavailable")
	}
	if sessionID == "" {
		sessionID = a.sessionID
	}
	doc, ok, err := a.docs.GetDocument(ctx, sessionID, DocumentNamespace, commandKey(id))
	if err != nil {
		return Record{}, err
	}
	if !ok {
		return Record{}, errors.New("command not found")
	}
	var record Record
	if err := json.Unmarshal(doc.Data, &record); err != nil {
		return Record{}, err
	}
	return record, nil
}

func (a *DocumentStoreAdapter) ListCommands(ctx context.Context, sessionID, executionID string) ([]Record, error) {
	if a == nil || a.docs == nil {
		return nil, errors.New("command document store is unavailable")
	}
	if sessionID == "" {
		sessionID = a.sessionID
	}
	docs, err := a.docs.ListDocuments(ctx, sessionID, DocumentNamespace)
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(docs))
	for _, doc := range docs {
		var record Record
		if err := json.Unmarshal(doc.Data, &record); err != nil {
			return nil, err
		}
		if executionID != "" && record.Info.ExecutionID != executionID {
			continue
		}
		out = append(out, record)
	}
	return out, nil
}

// InterruptCommands is a no-op when scoped to generic DocumentStore (callers
// with known session IDs can call InterruptSessionCommands on startup).
func (a *DocumentStoreAdapter) InterruptCommands(context.Context) error {
	return nil
}

// InterruptSessionCommands marks any active command records for sessionID as interrupted.
func (a *DocumentStoreAdapter) InterruptSessionCommands(ctx context.Context, sessionID string) error {
	records, err := a.ListCommands(ctx, sessionID, "")
	if err != nil {
		return err
	}
	for _, rec := range records {
		if rec.Info.Status.Active() {
			rec.Info.Status = "interrupted"
			if err := a.SaveCommand(ctx, rec); err != nil {
				return err
			}
		}
	}
	return nil
}
