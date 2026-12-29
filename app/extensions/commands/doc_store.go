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

// CommandDocuments couples the document write path to its derived index.
type CommandDocuments interface {
	storage.DocumentStore
	storage.CommandIndex
}

type DocumentStoreAdapter struct{ CommandDocuments }

func NewDocumentStore(docs CommandDocuments) *DocumentStoreAdapter {
	return &DocumentStoreAdapter{docs}
}

func (a *DocumentStoreAdapter) SaveCommand(ctx context.Context, record *Record) error {
	if a == nil || a.CommandDocuments == nil {
		return errors.New("command document store is unavailable")
	}
	sid := record.Info.SessionID
	if sid == "" || strings.TrimSpace(record.Info.ID) == "" {
		return errors.New("command session ID and ID are required")
	}
	if !tool.ValidCommandSnapshot(record.Head, record.Output, record.End, record.Screen) {
		return errors.New("invalid command output range")
	}
	payload, err := json.Marshal(record)
	if err != nil {
		return err
	}
	doc, _, err := a.MutateDocument(ctx, sid, storage.CommandNamespace, record.Info.ID, "", func(current *storage.Document) (*storage.Document, error) {
		if current == nil {
			if record.version != 0 || record.Info.Status != tool.CommandRunning || record.End != 0 {
				return nil, storage.ErrDocumentConflict
			}
			if !record.validHistoryBinding() {
				return nil, errors.New("invalid command history binding")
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
			if newBase < oldBase || len(old.Head) != 0 && !bytes.Equal(old.Head, record.Head) {
				return nil, storage.ErrDocumentConflict
			}
			if oldBase == 0 && len(record.Head) > 0 {
				n := min(len(old.Output), len(record.Head))
				if !bytes.Equal(old.Output[:n], record.Head[:n]) {
					return nil, storage.ErrDocumentConflict
				}
			}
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

func (r Record) validHistoryBinding() bool {
	if r.Info.HistoryBinding == "" {
		return r.Info.HistoryPermission == ""
	}
	return r.Info.HistoryPermission != "" && r.Info.AgentID == "lead" && !r.Info.Background && !r.Request.Background &&
		r.Request.Terminal == nil && r.Info.ExecutionID != "" && r.Info.InvocationID != ""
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
	return sameOwner(a.header(), b.header()) && bytes.Equal(left, right)
}

func sameOwner(a, b storage.CommandHeader) bool {
	return a.Info.HistoryBinding == b.Info.HistoryBinding && a.Info.HistoryPermission == b.Info.HistoryPermission &&
		a.Supervised == b.Supervised && a.Info.ID == b.Info.ID && a.Info.SessionID == b.Info.SessionID &&
		a.Info.InvocationID == b.Info.InvocationID && a.Info.ExecutionID == b.Info.ExecutionID && a.Info.AgentID == b.Info.AgentID &&
		a.Info.TaskID == b.Info.TaskID && a.Info.Background == b.Info.Background && a.Info.StartedAt.Equal(b.Info.StartedAt) && a.Info.Command == b.Info.Command
}

func decodeRecord(doc *storage.Document) (Record, error) {
	var r Record
	if err := json.Unmarshal(doc.Data, &r); err != nil {
		return Record{}, err
	}
	if doc.SessionID != r.Info.SessionID || doc.Key != r.Info.ID || !r.validHistoryBinding() || !tool.ValidCommandSnapshot(r.Head, r.Output, r.End, r.Screen) {
		return Record{}, errors.New("invalid command document")
	}
	r.version = doc.Version
	return r, nil
}

func (a *DocumentStoreAdapter) GetCommand(ctx context.Context, sessionID, id string) (Record, error) {
	if a == nil || a.CommandDocuments == nil {
		return Record{}, errors.New("command document store is unavailable")
	}
	doc, ok, err := a.GetDocument(ctx, sessionID, storage.CommandNamespace, id)
	if err != nil {
		return Record{}, err
	}
	if !ok {
		return Record{}, errors.New("command not found")
	}
	return decodeRecord(doc)
}

func (r Record) header() storage.CommandHeader {
	return storage.CommandHeader{Info: r.Info, Supervised: r.Supervised}
}

// Read the body only for an operation that needs it and check that the
// immutable identity still matches the indexed observation.
func (m *Manager) load(ctx context.Context, h storage.CommandHeader) (Record, error) {
	r, err := m.store.GetCommand(ctx, h.Info.SessionID, h.Info.ID)
	if err != nil {
		return Record{}, err
	}
	if !sameOwner(h, r.header()) {
		return Record{}, errors.New("command ownership changed during lookup")
	}
	return r, nil
}

// A shared store can contain live workers owned by another process.
func (a *DocumentStoreAdapter) InterruptCommands(context.Context) error { return nil }
