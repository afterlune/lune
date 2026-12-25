package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"strings"

	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/tool"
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

func (a *DocumentStoreAdapter) SaveCommand(ctx context.Context, record *Record) error {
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
	if record.End < int64(len(record.Output)) || len(record.Output) > OutputLimit {
		return errors.New("invalid command output range")
	}
	record.Info.SessionID = sid
	payload, err := json.Marshal(record)
	if err != nil {
		return err
	}
	doc, _, err := a.docs.MutateDocument(ctx, sid, DocumentNamespace, commandKey(record.Info.ID), "", func(current *storage.Document) (*storage.Document, error) {
		if current == nil {
			if record.version != 0 || record.Info.Status != tool.CommandRunning || record.End != 0 {
				return nil, storage.ErrDocumentConflict
			}
		} else {
			if current.Version != record.version {
				return nil, storage.ErrDocumentConflict
			}
			old, err := decodeRecord(current)
			if err != nil {
				return nil, err
			}
			if !sameCommand(old, *record) || !old.Info.Status.Active() || old.Info.Status == tool.CommandStopping && record.Info.Status == tool.CommandRunning || record.End < old.End {
				return nil, storage.ErrDocumentConflict
			}
			// Bytes already published at an absolute cursor are immutable.
			oldBase := old.End - int64(len(old.Output))
			newBase := record.End - int64(len(record.Output))
			start := max(oldBase, newBase)
			if start < old.End && !bytes.Equal(old.Output[start-oldBase:], record.Output[start-newBase:old.End-newBase]) {
				return nil, storage.ErrDocumentConflict
			}
		}
		return &storage.Document{Data: payload}, nil
	}, nil)
	if err == nil {
		record.version = doc.Version
	}
	return err
}

func sameCommand(a, b Record) bool {
	left, err := json.Marshal(a.Request)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b.Request)
	if err != nil {
		return false
	}
	return a.Supervised == b.Supervised && a.Info.ID == b.Info.ID && a.Info.SessionID == b.Info.SessionID &&
		a.Info.InvocationID == b.Info.InvocationID && a.Info.ExecutionID == b.Info.ExecutionID &&
		a.Info.AgentID == b.Info.AgentID && a.Info.TaskID == b.Info.TaskID && a.Info.Background == b.Info.Background &&
		a.Info.StartedAt.Equal(b.Info.StartedAt) && a.Info.Command == b.Info.Command && bytes.Equal(left, right)
}

func decodeRecord(doc *storage.Document) (Record, error) {
	var r Record
	if err := json.Unmarshal(doc.Data, &r); err != nil {
		return Record{}, err
	}
	if doc.SessionID != r.Info.SessionID || doc.Key != r.Info.ID || r.End < int64(len(r.Output)) || len(r.Output) > OutputLimit {
		return Record{}, errors.New("invalid command document")
	}
	r.version = doc.Version
	return r, nil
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
	return decodeRecord(doc)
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
		record, err := decodeRecord(&doc)
		if err != nil {
			return nil, err
		}
		if executionID != "" && record.Info.ExecutionID != executionID {
			continue
		}
		out = append(out, record)
	}
	return out, nil
}

// A shared store can contain live workers owned by another process.
func (a *DocumentStoreAdapter) InterruptCommands(context.Context) error { return nil }
