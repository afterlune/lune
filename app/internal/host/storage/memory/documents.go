package memory

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

type docKey struct {
	sessionID string
	namespace string
	key       string
}

type receiptKey struct {
	sessionID string
	namespace string
	key       string
	receipt   string
}

func cloneDoc(d *storage.Document) *storage.Document {
	if d == nil {
		return nil
	}
	cp := *d
	cp.Data = append(json.RawMessage(nil), d.Data...)
	return &cp
}

func (s *SessionStore) GetDocument(_ context.Context, sessionID, namespace, key string) (*storage.Document, bool, error) {
	if sessionID == "" || namespace == "" || key == "" {
		return nil, false, errors.New("session id, namespace, and key are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, ok := s.docs[docKey{sessionID, namespace, key}]
	if !ok {
		return nil, false, nil
	}
	return cloneDoc(doc), true, nil
}

func (s *SessionStore) CommandHeaders(ctx context.Context, q storage.CommandQuery) ([]storage.CommandHeader, error) {
	if q.SessionID == "" {
		return nil, errors.New("command session is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []storage.CommandHeader
	for _, h := range s.commandHeaders {
		if !q.Matches(h.Info) {
			continue
		}
		if h.Info.ExitCode != nil {
			code := *h.Info.ExitCode
			h.Info.ExitCode = &code
		}
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Info.ID < out[j].Info.ID })
	return out, nil
}

func (s *SessionStore) HasReadableCommand(ctx context.Context, session, execution, agent string) (bool, error) {
	if session == "" {
		return false, errors.New("command session is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for _, h := range s.commandHeaders {
		if h.Info.ReadableBy(session, execution, agent) {
			return true, nil
		}
	}
	return false, nil
}

func (s *SessionStore) MutateDocument(
	_ context.Context,
	sessionID, namespace, key, receipt string,
	mutate func(current *storage.Document) (next *storage.Document, err error),
	event func(next *storage.Document) json.RawMessage,
) (*storage.Document, bool, error) {
	if sessionID == "" || namespace == "" || key == "" || mutate == nil {
		return nil, false, errors.New("session id, namespace, key, and mutate function are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mutateDocumentLocked(sessionID, namespace, key, receipt, mutate, event)
}

func (s *SessionStore) mutateDocumentLocked(sessionID, namespace, key, receipt string, mutate func(*storage.Document) (*storage.Document, error), event func(*storage.Document) json.RawMessage) (*storage.Document, bool, error) {
	dk := docKey{sessionID, namespace, key}
	current := s.docs[dk]
	rk := receiptKey{sessionID, namespace, key, receipt}
	if receipt != "" && s.docReceipts[rk] {
		return cloneDoc(current), false, nil
	}
	next, err := mutate(cloneDoc(current))
	if err != nil {
		return nil, false, err
	}
	now := time.Now().UTC()
	var stored *storage.Document
	if next != nil {
		if !json.Valid(next.Data) {
			return nil, false, errors.New("document data must be valid JSON")
		}
		ver := int64(1)
		if current != nil {
			ver = current.Version + 1
		}
		stored = &storage.Document{
			SessionID: sessionID,
			Namespace: namespace,
			Key:       key,
			Version:   ver,
			Data:      append(json.RawMessage(nil), next.Data...),
			UpdatedAt: now,
		}
	}
	var payload json.RawMessage
	if event != nil {
		payload = event(cloneDoc(stored))
		if len(payload) > 0 && !json.Valid(payload) {
			return nil, false, errors.New("document event payload must be valid JSON")
		}
	}
	if namespace == storage.CommandNamespace && stored != nil {
		var h storage.CommandHeader
		if err := json.Unmarshal(stored.Data, &h); err != nil || !h.Valid(sessionID, key) {
			return nil, false, errors.New("invalid command metadata")
		}
		s.commandHeaders[dk] = h
	}
	if receipt != "" {
		s.docReceipts[rk] = true
	}
	if stored == nil {
		delete(s.docs, dk)
		delete(s.commandHeaders, dk)
	} else {
		s.docs[dk] = cloneDoc(stored)
	}
	if len(payload) > 0 {
		s.appendEventLocked(sessionID, payload, now)
	}
	return cloneDoc(stored), true, nil
}
