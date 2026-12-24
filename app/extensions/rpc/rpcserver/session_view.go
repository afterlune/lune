package rpcserver

import (
	"encoding/json"
	"errors"

	"github.com/afterlune/lune/app/extensions/workflow/goals"
	core "github.com/afterlune/lune/app/internal/host"
)

// The first page owns the cursor, live draft and task state. Later pages
// extend only that exact transcript. A changing draft does not starve paging.
type viewPage struct {
	Session    *sessionSummary      `json:"session,omitempty"`
	State      *core.RuntimeState   `json:"state,omitempty"`
	Goal       *goals.Goal          `json:"goal,omitempty"`
	LastResult *core.TurnResult     `json:"lastResult,omitempty"`
	Pending    []any                `json:"pending,omitempty"`
	Draft      *core.AnswerDraft    `json:"draft,omitempty"`
	Cursor     int64                `json:"cursor"`
	Revision   string               `json:"revision"`
	Entries    []core.TimelineEntry `json:"entries"`
	NextOffset int                  `json:"nextOffset"`
	Done       bool                 `json:"done"`
}

func (c *connection) sessionView(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		SessionID string `json:"sessionId"`
		Offset    int    `json:"offset"`
		Revision  string `json:"revision"`
	}
	if err := c.readParams(raw, &p); err != nil {
		return nil, err
	}
	if p.Offset < 0 || p.Offset > 0 && p.Revision == "" {
		return nil, &rpcError{Code: -32602, Message: "invalid session view offset or revision"}
	}
	return c.withDormantRuntime(c.ctx, p.SessionID, func(runtime *core.SessionRuntime) (any, error) {
		v, err := runtime.View(c.ctx)
		if err != nil {
			return nil, err
		}
		if p.Revision != "" && p.Revision != v.Revision {
			return nil, errors.New("session view changed while loading")
		}
		if p.Offset > len(v.Entries) {
			return nil, errors.New("invalid session view offset")
		}
		page := viewPage{Revision: v.Revision, NextOffset: p.Offset}
		if p.Offset == 0 {
			summary := summarizeSession(v.Session)
			page.Session, page.State, page.Cursor, page.Draft = &summary, &v.State, v.Cursor, v.Draft
			page.LastResult = v.LastResult
			page.Pending = c.server.enrichPendingRequests(c.ctx, p.SessionID, v.Pending)
			page.Goal, err = c.server.goals.GetGoal(c.ctx, p.SessionID)
			if err != nil {
				return nil, err
			}
		}
		header, err := json.Marshal(page)
		if err != nil {
			return nil, err
		}
		size := len(header)
		const max = MaxMessageBytes - 4096
		if size > max {
			return nil, errors.New("session view exceeds maximum response size")
		}
		for page.NextOffset < len(v.Entries) && page.NextOffset-p.Offset < 100 {
			data, err := json.Marshal(v.Entries[page.NextOffset])
			if err != nil {
				return nil, err
			}
			if size+len(data)+1 > max || page.NextOffset > p.Offset && size+len(data) > 6<<20 {
				break
			}
			size += len(data) + 1
			page.NextOffset++
		}
		page.Done = page.NextOffset == len(v.Entries)
		if !page.Done && page.NextOffset == p.Offset {
			return nil, errors.New("timeline item exceeds maximum response size")
		}
		page.Entries = v.Entries[p.Offset:page.NextOffset]
		return page, nil
	})
}
