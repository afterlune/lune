package commands

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/tool"
)

// References rediscovers foreground log IDs even if a summary discarded
// them. Consult the existing header index only. A later read must pass its
// own authorization, regardless of which references were returned.
func (m *Manager) References(ctx context.Context, before string, limit int) ([]tool.CommandInfo, bool, error) {
	who := tool.CallIdentityFromContext(ctx)
	if who.SessionID == "" || who.ExecutionID == "" || who.AgentID == "" || limit <= 0 {
		return nil, false, errors.New("invalid command reference request")
	}
	candidates, err := m.visibleCommands(ctx, who, "")
	if err != nil {
		return nil, false, err
	}
	var refs []tool.CommandInfo
	for _, row := range candidates {
		if before != "" && row.Info.ID != before {
			continue
		}
		if before != "" {
			before = ""
			continue
		}
		if len(refs) == limit {
			return refs, true, nil
		}
		refs = append(refs, row.Info.CommandInfo)
	}
	if before != "" {
		return nil, false, errors.New("unavailable command reference cursor")
	}
	return refs, false, nil
}

func newestFirst(rows []storage.CommandHeader) {
	slices.SortFunc(rows, func(a, b storage.CommandHeader) int {
		if d := b.Info.StartedAt.Compare(a.Info.StartedAt); d != 0 {
			return d
		}
		return cmp.Compare(a.Info.ID, b.Info.ID)
	})
}

// visibleCommands orders and filters headers before any log body is loaded.
func (m *Manager) visibleCommands(ctx context.Context, who tool.CallIdentity, execution string) ([]storage.CommandHeader, error) {
	h := tool.InvocationHistoryFromContext(ctx)
	if who.AgentID != "lead" || h.Binding == "" || h.Retained == nil {
		return nil, nil
	}
	rows, err := m.store.CommandHeaders(ctx, storage.CommandQuery{SessionID: who.SessionID, ExecutionID: execution})
	if err != nil {
		return nil, err
	}
	newestFirst(rows)
	var origins []tool.InvocationRef
	candidates := rows[:0]
	for _, row := range rows {
		live := row.Info.Status.Active() && execution != "" && execution == who.ExecutionID
		if !live && !confirmedLog(row.Info.Status) {
			continue
		}
		if ref, ok := logReference(row.Info, h, who.SessionID, who.AgentID); ok {
			candidates = append(candidates, row)
			origins = append(origins, ref)
		}
	}
	allowed, err := h.Retained(ctx, origins)
	if err != nil {
		return nil, err
	}
	if len(allowed) != len(candidates) {
		return nil, errors.New("invalid command authorization result")
	}

	visible := candidates[:0]
	for i, row := range candidates {
		if allowed[i] {
			visible = append(visible, row)
		}
	}
	return visible, nil
}

// CommandEvidence reads a bounded chronological window of the most recent
// model-visible logs for one execution. Never use unscoped host inspection.
func (m *Manager) CommandEvidence(ctx context.Context, session, execution string, limit int) ([]tool.CommandOutput, error) {
	if m == nil {
		return nil, nil
	}
	who := tool.CallIdentityFromContext(ctx)
	if session == "" || who.SessionID != session || execution == "" || limit <= 0 {
		return nil, errors.New("invalid command evidence request")
	}
	rows, err := m.visibleCommands(ctx, who, execution)
	if err != nil {
		return nil, err
	}
	rows = rows[:min(len(rows), limit)]
	slices.Reverse(rows)
	out := make([]tool.CommandOutput, 0, len(rows))
	for _, row := range rows {
		// The batch already checked origins. The immutable body must
		// still match its header. A live job needs its latest snapshot.
		var page tool.CommandOutput
		if row.Info.Status.Active() {
			page, err = m.Read(ctx, session, row.Info.ID, execution, who.AgentID, tool.CommandReadOptions{})
		} else {
			record, loadErr := m.load(ctx, row)
			if loadErr != nil {
				return nil, loadErr
			}
			if record.Info.Status != row.Info.Status {
				return nil, errors.New("terminal command status changed")
			}
			page, err = output(record, tool.CommandReadOptions{})
		}
		if err != nil {
			return nil, err
		}
		out = append(out, page)
	}
	return out, nil
}
