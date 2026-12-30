package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Manual compaction has no queued turn or agent checkpoint. Journal each
// provider reply before usage settlement, including intermediate local
// summaries. A retry can rebuild the candidate without redispatching them.
type manualCompaction struct {
	Execution string           `json:"execution_id"`
	Binding   string           `json:"binding"`
	Budget    int64            `json:"budget"`
	Through   int              `json:"through"`
	Calls     []compactionCall `json:"calls,omitempty"`

	core    *Core
	session string
	version int64
	next    int
	key     string
	err     error
}

type compactionCall struct {
	Key         string
	Usage       UsageRecord
	Reservation int64
	Response    *model.ModelResponse   `json:",omitempty"`
	Native      *model.ProviderContext `json:",omitempty"`
	Unsupported bool                   `json:",omitempty"`
}

var errCompactionPending = errors.New("compaction settlement pending; retry /compact before continuing")

func (c *Core) requireSettledCompaction(ctx context.Context, id string) error {
	_, found, err := c.documents.GetDocument(ctx, id, storage.CompactionNamespace, storage.PendingCompaction)
	if err != nil {
		return err
	}
	if found {
		return errCompactionPending
	}
	return nil
}

func (c *Core) pendingCompaction(ctx context.Context, id string) (*manualCompaction, error) {
	doc, found, err := c.documents.GetDocument(ctx, id, storage.CompactionNamespace, storage.PendingCompaction)
	if err != nil || !found {
		return nil, err
	}
	m := &manualCompaction{core: c, session: id, version: doc.Version}
	if json.Unmarshal(doc.Data, m) != nil || m.Execution == "" || m.Binding == "" {
		return nil, errors.New("invalid pending compaction")
	}
	return m, nil
}

func (m *manualCompaction) save(ctx context.Context) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	doc, _, err := m.core.documents.MutateDocument(ctx, m.session, storage.CompactionNamespace, storage.PendingCompaction, "", func(old *storage.Document) (*storage.Document, error) {
		if old == nil && m.version != 0 || old != nil && old.Version != m.version {
			return nil, storage.ErrDocumentConflict
		}
		return &storage.Document{Data: raw}, nil
	}, nil)
	if err != nil {
		// Distinguish a lost acknowledgement from a write that never committed.
		current, ok, readErr := m.core.documents.GetDocument(ctx, m.session, storage.CompactionNamespace, storage.PendingCompaction)
		if readErr != nil || !ok || current.Version != m.version+1 || !bytes.Equal(current.Data, raw) {
			return err
		}
		doc = current
	}
	m.version = doc.Version
	return nil
}

func (m *manualCompaction) finish(ctx context.Context) error {
	if err := m.core.budgets.FinishManualCompaction(ctx, m.session, m.Execution, m.version); err != nil {
		// The journal and budget disappear in the same transaction.
		if _, found, readErr := m.core.documents.GetDocument(ctx, m.session, storage.CompactionNamespace, storage.PendingCompaction); readErr != nil || found {
			return errors.Join(errCompactionPending, err)
		}
	}
	return nil
}

func (m *manualCompaction) settle(ctx context.Context) error {
	for _, call := range m.Calls {
		if call.Usage.ExecutionID != m.Execution || call.Usage.RequestID == "" {
			return storage.ErrCheckpointConflict
		}
		if err := m.core.persistUsage(ctx, m.session, call.Usage, call.Reservation); err != nil {
			return err
		}
	}
	return nil
}

// Fingerprint the logical input before reservation can narrow the output cap.
// Never reuse an answer for a different model, history or summary pass.
func (m *manualCompaction) replay(req model.ModelRequest, explicit bool) (*model.ModelResponse, error, bool) {
	if m == nil {
		return nil, nil, false
	}
	if m.err != nil {
		return nil, errCompactionPending, true
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err, true
	}
	m.key = fmt.Sprintf("%t:%x", explicit, sha256.Sum256(raw))
	if m.next == len(m.Calls) {
		return nil, nil, false
	}
	call := m.Calls[m.next]
	if call.Key != m.key {
		return nil, errors.New("compaction input changed; cached response cannot be applied"), true
	}
	m.next++
	if call.Unsupported {
		return nil, model.ErrCompactionUnsupported, true
	}
	// Intermediate failed attempts have already been charged. A successful
	// retry of the same input may follow them in the journal.
	for call.Usage.Failed && m.next < len(m.Calls) && m.Calls[m.next].Key == m.key {
		call = m.Calls[m.next]
		m.next++
	}
	if call.Usage.Failed || call.Response == nil {
		return nil, errors.New("previous compaction request failed"), true
	}
	call.Response.ProviderContext = call.Native
	return call.Response, nil, true
}

func (m *manualCompaction) record(ctx context.Context, r UsageRecord, o usageObservation) error {
	call := compactionCall{Key: m.key, Usage: r, Reservation: o.reservationID, Unsupported: o.unsupported}
	if !r.Failed && o.response != nil {
		call.Response = o.response
		call.Native = o.response.ProviderContext
	}
	m.Calls = append(m.Calls, call)
	m.next++
	return m.save(ctx)
}

// Replay is protected by the session lease and the ordinary task admission
// fence. Until the usage transaction commits no new model request can run.
func (c *Core) runManualCompaction(ctx context.Context, setup *taskRunSetup, r *turnContext, m *manualCompaction) (CompactionResult, error) {
	var result CompactionResult
	cleanup := context.WithoutCancel(ctx)
	if m == nil {
		m = &manualCompaction{
			core: c, session: setup.saved.ID, Execution: setup.taskOptions.ExecutionID,
			Binding: setup.taskOptions.ModelBinding, Budget: setup.taskOptions.Execution.TokenBudget,
			Through: setup.saved.SessionUsage.Requests,
		}
		if err := m.save(ctx); err != nil {
			return result, err
		}
		if err := c.resetTaskUsage(ctx, m.session); err != nil {
			return result, errors.Join(err, m.finish(cleanup))
		}
	} else {
		// A previous commit can have succeeded even if its acknowledgement
		// or the subsequent journal cleanup was lost.
		if last := setup.taskOptions.Conversation.LastRequest.Compaction; last != nil && last.Execution == m.Execution {
			return CompactionResult{Compacted: true, After: last.Tokens, Backend: last.Backend, Strategy: last.Strategy}, m.finish(cleanup)
		}
		if err := m.settle(ctx); err != nil {
			return result, errors.Join(errCompactionPending, err)
		}
		n, err := c.budgets.ExecutionRequestCount(ctx, m.Execution)
		if err != nil {
			return result, err
		}
		if n != len(m.Calls) || m.Binding != setup.taskOptions.ModelBinding {
			return result, errors.Join(errors.New("compaction interrupted or model changed; no request repeated"), m.finish(cleanup))
		}
	}
	if err := c.bindBudget(ctx, r, setup); err != nil {
		return result, errors.Join(err, m.finish(cleanup))
	}
	r.requester.manual = m
	result, err := r.Compact(ctx)
	if m.err != nil {
		return result, errors.Join(errCompactionPending, m.err)
	}
	if err == nil && result.Compacted {
		if ctx.Err() != nil {
			return result, errors.Join(ctx.Err(), m.finish(cleanup))
		}
		r.taskOptions.Conversation.LastRequest.Compaction = &modelruntime.CompactionSnapshot{
			Execution: m.Execution, Through: m.Through + len(m.Calls), Tokens: result.After,
			Backend: result.Backend, Strategy: result.Strategy,
		}
		if saveErr := c.saveHistoryUsage(ctx, m.session, r); saveErr != nil {
			return result, errors.Join(errCompactionPending, fmt.Errorf("save compacted context: %w", saveErr))
		}
	}
	return result, errors.Join(err, m.finish(cleanup))
}
