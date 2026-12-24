package memory

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

type usageLog struct {
	entries []json.RawMessage
	keys    map[storage.UsageKey]bool
}

func (s *SessionStore) usageLocked(id string) *usageLog {
	if s.usage[id] == nil {
		s.usage[id] = &usageLog{keys: make(map[storage.UsageKey]bool)}
	}
	return s.usage[id]
}

func (s *SessionStore) CommitUsage(ctx context.Context, id, workspace string, w storage.UsageWrite) error {
	if w.Key.RequestID == "" || w.Build == nil {
		return errors.New("usage request identity and projection are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	log := s.usageLocked(id)
	dup := log.keys[w.Key]
	var change storage.UsageChange
	err := s.mutateSessionMapLocked(id, workspace, false, func(m map[string]json.RawMessage) error {
		return mutateFieldsInMap(m, usageFieldGroup, func(prev json.RawMessage) (json.RawMessage, error) {
			var err error
			change, err = w.Build(prev, dup)
			if err != nil {
				return nil, err
			}
			if dup {
				return prev, nil
			}
			if !json.Valid(change.Record) || !json.Valid(change.Event) {
				return nil, errors.New("invalid usage record or event")
			}
			return change.Projection, nil
		})
	})
	if err != nil || dup {
		return err
	}
	log.keys[w.Key] = true
	log.entries = append(log.entries, cloneRaw(change.Record))
	s.appendEventLocked(id, change.Event, time.Now())
	return nil
}
func (s *SessionStore) ResetTaskUsage(ctx context.Context, id, workspace string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.mutateSessionMapLocked(id, workspace, false, func(m map[string]json.RawMessage) error {
		return mutateFieldsInMap(m, taskUsageFieldGroup, storage.ResetTaskUsage)
	}); err != nil {
		return err
	}
	log := s.usageLocked(id)
	log.entries = append(log.entries, nil)
	return nil
}

func (s *SessionStore) UsageHistory(ctx context.Context, id string) ([]json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []json.RawMessage
	if log := s.usage[id]; log != nil {
		for _, item := range log.entries {
			out = append(out, cloneRaw(item))
		}
	}
	return out, ctx.Err()
}
