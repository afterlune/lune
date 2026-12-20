package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/storage"
	graph "github.com/afterlune/luneGraph"
	"github.com/afterlune/luneGraph/checkpoint"
)

type graphCheckpointStore interface {
	graph.Store[agentgraph.State]
	Close() error
}

type jsonGraphStore struct {
	inner storage.GraphStore
	codec checkpoint.JSON[agentgraph.State]
}

func (s *jsonGraphStore) ExtensionType() string {
	if s == nil || s.inner == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%T", s.inner)
}

func newJSONGraphStore(inner storage.GraphStore) graphCheckpointStore {
	if inner == nil {
		return nil
	}
	return &jsonGraphStore{inner: inner}
}

func (s *jsonGraphStore) Close() error {
	if s == nil || s.inner == nil {
		return nil
	}
	return s.inner.Close()
}

func (s *jsonGraphStore) encodeState(state agentgraph.State) (json.RawMessage, error) {
	encoded, err := s.codec.Append(nil, state)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(encoded), nil
}

func (s *jsonGraphStore) decodeState(raw json.RawMessage) (agentgraph.State, error) {
	if len(raw) == 0 {
		return agentgraph.State{}, nil
	}
	return s.codec.Unmarshal(raw)
}

func (s *jsonGraphStore) Create(ctx context.Context, cp graph.Checkpoint[agentgraph.State]) error {
	if s == nil || s.inner == nil {
		return errors.New("graph checkpoint store is unavailable")
	}
	out := graph.Checkpoint[json.RawMessage]{
		FormatVersion:    cp.FormatVersion,
		RunID:            cp.RunID,
		DefinitionID:     cp.DefinitionID,
		Revision:         cp.Revision,
		Steps:            cp.Steps,
		NextID:           cp.NextID,
		ScheduleCursor:   cp.ScheduleCursor,
		Completed:        cp.Completed,
		HadLocalFailures: cp.HadLocalFailures,
	}
	if cp.Failure != nil {
		f := *cp.Failure
		out.Failure = &f
	}
	if cp.Final != nil {
		raw, err := s.encodeState(*cp.Final)
		if err != nil {
			return fmt.Errorf("encode checkpoint final state: %w", err)
		}
		out.Final = &raw
	}
	if len(cp.Invocations) > 0 {
		out.Invocations = make([]graph.Invocation[json.RawMessage], len(cp.Invocations))
		for i, inv := range cp.Invocations {
			raw, err := s.encodeState(inv.State)
			if err != nil {
				return fmt.Errorf("encode invocation %s state: %w", inv.ID, err)
			}
			out.Invocations[i] = graph.Invocation[json.RawMessage]{
				ID:           inv.ID,
				CallID:       inv.CallID,
				Node:         inv.Node,
				State:        raw,
				Status:       inv.Status,
				GroupID:      inv.GroupID,
				ChildGroupID: inv.ChildGroupID,
				BranchIndex:  inv.BranchIndex,
				Continuation: inv.Continuation,
				Attempt:      inv.Attempt,
				WakeAt:       inv.WakeAt,
			}
		}
	}
	if len(cp.Groups) > 0 {
		out.Groups = make([]graph.ActivationGroup, len(cp.Groups))
		for i, grp := range cp.Groups {
			out.Groups[i] = grp
			out.Groups[i].Branches = slices.Clone(grp.Branches)
		}
	}
	return s.inner.Create(ctx, out)
}

func (s *jsonGraphStore) Load(ctx context.Context, runID string) (graph.Checkpoint[agentgraph.State], error) {
	if s == nil || s.inner == nil {
		return graph.Checkpoint[agentgraph.State]{}, errors.New("graph checkpoint store is unavailable")
	}
	rawCP, err := s.inner.Load(ctx, runID)
	if err != nil {
		return graph.Checkpoint[agentgraph.State]{}, err
	}
	out := graph.Checkpoint[agentgraph.State]{
		FormatVersion:    rawCP.FormatVersion,
		RunID:            rawCP.RunID,
		DefinitionID:     rawCP.DefinitionID,
		Revision:         rawCP.Revision,
		Steps:            rawCP.Steps,
		NextID:           rawCP.NextID,
		ScheduleCursor:   rawCP.ScheduleCursor,
		Completed:        rawCP.Completed,
		HadLocalFailures: rawCP.HadLocalFailures,
	}
	if rawCP.Failure != nil {
		f := *rawCP.Failure
		out.Failure = &f
	}
	if rawCP.Final != nil {
		state, decErr := s.decodeState(*rawCP.Final)
		if decErr != nil {
			return graph.Checkpoint[agentgraph.State]{}, fmt.Errorf("decode checkpoint final state: %w", decErr)
		}
		out.Final = &state
	}
	if len(rawCP.Invocations) > 0 {
		out.Invocations = make([]graph.Invocation[agentgraph.State], len(rawCP.Invocations))
		for i, inv := range rawCP.Invocations {
			state, decErr := s.decodeState(inv.State)
			if decErr != nil {
				return graph.Checkpoint[agentgraph.State]{}, fmt.Errorf("decode invocation %s state: %w", inv.ID, decErr)
			}
			out.Invocations[i] = graph.Invocation[agentgraph.State]{
				ID:           inv.ID,
				CallID:       inv.CallID,
				Node:         inv.Node,
				State:        state,
				Status:       inv.Status,
				GroupID:      inv.GroupID,
				ChildGroupID: inv.ChildGroupID,
				BranchIndex:  inv.BranchIndex,
				Continuation: inv.Continuation,
				Attempt:      inv.Attempt,
				WakeAt:       inv.WakeAt,
			}
		}
	}
	if len(rawCP.Groups) > 0 {
		out.Groups = make([]graph.ActivationGroup, len(rawCP.Groups))
		for i, grp := range rawCP.Groups {
			out.Groups[i] = grp
			out.Groups[i].Branches = slices.Clone(grp.Branches)
		}
	}
	return out, nil
}

func (s *jsonGraphStore) LoadHeader(ctx context.Context, runID string) (graph.Header, error) {
	if s == nil || s.inner == nil {
		return graph.Header{}, errors.New("graph checkpoint store is unavailable")
	}
	return s.inner.LoadHeader(ctx, runID)
}

func (s *jsonGraphStore) Commit(ctx context.Context, expectedRevision uint64, change graph.Change[agentgraph.State]) error {
	if s == nil || s.inner == nil {
		return errors.New("graph checkpoint store is unavailable")
	}
	out := graph.Change[json.RawMessage]{
		Header:               change.Header.Clone(),
		ExpectedDefinitionID: change.ExpectedDefinitionID,
		DeleteInvocations:    slices.Clone(change.DeleteInvocations),
		DeleteGroups:         slices.Clone(change.DeleteGroups),
	}
	if change.Final != nil {
		raw, err := s.encodeState(*change.Final)
		if err != nil {
			return fmt.Errorf("encode committed final state: %w", err)
		}
		out.Final = &raw
	}
	if len(change.UpsertInvocations) > 0 {
		out.UpsertInvocations = make([]graph.Invocation[json.RawMessage], len(change.UpsertInvocations))
		for i, inv := range change.UpsertInvocations {
			raw, err := s.encodeState(inv.State)
			if err != nil {
				return fmt.Errorf("encode committed invocation %s state: %w", inv.ID, err)
			}
			out.UpsertInvocations[i] = graph.Invocation[json.RawMessage]{
				ID:           inv.ID,
				CallID:       inv.CallID,
				Node:         inv.Node,
				State:        raw,
				Status:       inv.Status,
				GroupID:      inv.GroupID,
				ChildGroupID: inv.ChildGroupID,
				BranchIndex:  inv.BranchIndex,
				Continuation: inv.Continuation,
				Attempt:      inv.Attempt,
				WakeAt:       inv.WakeAt,
			}
		}
	}
	if len(change.UpsertGroups) > 0 {
		out.UpsertGroups = make([]graph.ActivationGroup, len(change.UpsertGroups))
		for i, grp := range change.UpsertGroups {
			out.UpsertGroups[i] = grp
			out.UpsertGroups[i].Branches = slices.Clone(grp.Branches)
		}
	}
	return s.inner.Commit(ctx, expectedRevision, out)
}

func (s *jsonGraphStore) Delete(ctx context.Context, runID string) error {
	if s == nil || s.inner == nil {
		return errors.New("graph checkpoint store is unavailable")
	}
	return s.inner.Delete(ctx, runID)
}
