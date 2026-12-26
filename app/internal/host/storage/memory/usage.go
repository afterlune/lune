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
	ordered []storage.UsageKey
	keys    map[storage.UsageKey]bool
}

func (s *SessionStore) usageLocked(id string) *usageLog {
	if s.usage[id] == nil {
		s.usage[id] = &usageLog{keys: make(map[storage.UsageKey]bool)}
	}
	return s.usage[id]
}

func (s *SessionStore) CommitUsage(ctx context.Context, id, workspace string, w storage.UsageWrite) error {
	if err := w.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	log := s.usageLocked(id)
	dup := log.keys[w.Key]
	var budget *budgetEntry
	if w.ReservationID != 0 {
		budget = s.budgets[w.Key.ExecutionID]
		if budget == nil || budget.sessionID != id {
			return storage.ErrCheckpointConflict
		}
		actual, settled := budget.actual[w.ReservationID]
		if _, ok := budget.reserved[w.ReservationID]; !ok || settled != dup || dup && actual != w.ActualTokens {
			return storage.ErrCheckpointConflict
		}
	}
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
	if budget != nil {
		budget.actual[w.ReservationID] = w.ActualTokens
	}
	log.keys[w.Key] = true
	log.ordered = append(log.ordered, w.Key)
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
	log.ordered = append(log.ordered, storage.UsageKey{})
	return nil
}

func (s *SessionStore) RepairUsage(ctx context.Context, id string, build storage.UsageRebuilder) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot, err := s.recoveryLocked(ctx, id)
	if err != nil {
		return err
	}
	projection, err := build(snapshot)
	if err != nil || projection == nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.mutateSessionMapLocked(id, snapshot.Workspace, false, func(m map[string]json.RawMessage) error {
		return mutateFieldsInMap(m, usageFieldGroup, func(json.RawMessage) (json.RawMessage, error) { return projection, nil })
	})
}
