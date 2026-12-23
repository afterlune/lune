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

func (s *SessionStore) ListDocuments(_ context.Context, sessionID, namespace string) ([]storage.Document, error) {
	if sessionID == "" || namespace == "" {
		return nil, errors.New("session id and namespace are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.Document
	for k, doc := range s.docs {
		if k.sessionID == sessionID && k.namespace == namespace {
			out = append(out, *cloneDoc(doc))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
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
	dk := docKey{sessionID, namespace, key}
	current := cloneDoc(s.docs[dk])
	if receipt != "" {
		rk := receiptKey{sessionID, namespace, key, receipt}
		if s.docReceipts[rk] {
			return current, false, nil
		}
		s.docReceipts[rk] = true
	}
	next, err := mutate(cloneDoc(current))
	if err != nil {
		if receipt != "" {
			delete(s.docReceipts, receiptKey{sessionID, namespace, key, receipt})
		}
		return nil, false, err
	}
	now := time.Now().UTC()
	var stored *storage.Document
	if next == nil {
		delete(s.docs, dk)
	} else {
		if !json.Valid(next.Data) {
			if receipt != "" {
				delete(s.docReceipts, receiptKey{sessionID, namespace, key, receipt})
			}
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
		s.docs[dk] = cloneDoc(stored)
	}
	if event != nil {
		if payload := event(cloneDoc(stored)); len(payload) > 0 && json.Valid(payload) {
			s.appendEventLocked(sessionID, payload, now)
		}
	}
	return cloneDoc(stored), true, nil
}

func (s *SessionStore) DeleteDocuments(_ context.Context, sessionID, namespace string) error {
	if sessionID == "" || namespace == "" {
		return errors.New("session id and namespace are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.docs {
		if k.sessionID == sessionID && k.namespace == namespace {
			delete(s.docs, k)
		}
	}
	for rk := range s.docReceipts {
		if rk.sessionID == sessionID && rk.namespace == namespace {
			delete(s.docReceipts, rk)
		}
	}
	return nil
}
