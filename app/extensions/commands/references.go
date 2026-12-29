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
	h := tool.InvocationHistoryFromContext(ctx)
	if who.AgentID != "lead" || h.Binding == "" || h.Retained == nil {
		return nil, false, nil
	}
	rows, err := m.store.CommandHeaders(ctx, storage.CommandQuery{SessionID: who.SessionID})
	if err != nil {
		return nil, false, err
	}
	slices.SortFunc(rows, func(a, b storage.CommandHeader) int {
		if d := b.Info.StartedAt.Compare(a.Info.StartedAt); d != 0 {
			return d
		}
		return cmp.Compare(a.Info.ID, b.Info.ID)
	})
	var origins []tool.InvocationRef
	candidates := rows[:0]
	for _, row := range rows {
		if !confirmedLog(row.Info.Status) {
			continue
		}
		if ref, ok := logReference(row.Info, h, who.SessionID, who.AgentID); ok {
			candidates = append(candidates, row)
			origins = append(origins, ref)
		}
	}
	allowed, err := h.Retained(ctx, origins)
	if err != nil {
		return nil, false, err
	}
	if len(allowed) != len(candidates) {
		return nil, false, errors.New("invalid command authorization result")
	}
	var refs []tool.CommandInfo
	for i, row := range candidates {
		if !allowed[i] || before != "" && row.Info.ID != before {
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
