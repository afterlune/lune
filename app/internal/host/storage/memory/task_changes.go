package memory

import (
	"context"
	"slices"

	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

func (s *SessionStore) changeSet(k commandKey) map[string]taskdiff.Entry {
	if s.changes[k] == nil {
		s.changes[k] = make(map[string]taskdiff.Entry)
	}
	return s.changes[k]
}
func uncertain(inv storage.ToolInvocation) bool {
	return (inv.Name == "edit_file" || inv.Name == "write_file") && inv.Status != storage.ToolInvocationCompleted
}

func (s *SessionStore) TaskChanges(ctx context.Context, session, id, after string, limit int) (taskdiff.Page, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := taskdiff.Page{Files: []taskdiff.File{}}
	for _, r := range slices.Backward(s.records[session]) {
		if (id == "" && r.Status != storage.QueuedTurnQueued) || r.ExecutionID == id {
			p.ExecutionID, p.Status = r.ExecutionID, r.Status
			break
		}
	}
	if p.ExecutionID == "" {
		return p, storage.ErrNotFound
	}
	files := s.changes[commandKey{session, p.ExecutionID}]
	_, p.Unverified = files[""]
	for _, inv := range s.invocations {
		if inv.SessionID == session && inv.ExecutionID == p.ExecutionID && uncertain(inv) {
			p.Unverified = true
			break
		}
	}
	var names []string
	for name, e := range files {
		if name > after && e.Visible() {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	limit = max(1, min(limit, taskdiff.MaxPage))
	if len(names) > limit {
		p.Next = names[limit-1]
		names = names[:limit]
	}
	for _, name := range names {
		f := files[name].File
		f.Lines = slices.Clone(f.Lines)
		p.Files = append(p.Files, f)
	}
	return p, nil
}
