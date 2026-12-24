package rpcserver

import (
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/afterlune/lune/app/extensions/workflow/goals"
	core "github.com/afterlune/lune/app/internal/host"
)

const viewPageTargetBytes = 6 << 20

// The first page owns the cursor, live draft and task state. Later pages
// extend only that exact transcript. A changing draft does not starve paging.
type viewPage struct {
	Session     *sessionSummary      `json:"session,omitempty"`
	State       *core.RuntimeState   `json:"state,omitempty"`
	Goal        *goals.Goal          `json:"goal,omitempty"`
	LastResult  *core.TurnResult     `json:"lastResult,omitempty"`
	Pending     []any                `json:"pending,omitempty"`
	Draft       *core.AnswerDraft    `json:"draft,omitempty"`
	Cursor      int64                `json:"cursor"`
	Revision    string               `json:"revision"`
	Entries     []core.TimelineEntry `json:"entries"`
	ReplaceFrom int                  `json:"replaceFrom"`
	NextOffset  int                  `json:"nextOffset"`
	Done        bool                 `json:"done"`
}

// A live subscription remembers only the last complete timeline's fingerprints.
// Hash the projection, including links and narration that later items can change.
type timelineBase struct {
	revision string
	hashes   [][sha256.Size]byte
}

func fingerprintTimeline(v core.SessionView) (timelineBase, error) {
	b := timelineBase{revision: v.Revision, hashes: make([][sha256.Size]byte, len(v.Entries))}
	for i := range v.Entries {
		data, err := json.Marshal(&v.Entries[i])
		if err != nil {
			return timelineBase{}, err
		}
		b.hashes[i] = sha256.Sum256(data)
	}
	return b, nil
}

func (c *connection) sessionView(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		SessionID      string `json:"sessionId"`
		SubscriptionID string `json:"subscriptionId"`
		BaseRevision   string `json:"baseRevision"`
		Offset         int    `json:"offset"`
		Revision       string `json:"revision"`
	}
	if err := c.readParams(raw, &p); err != nil {
		return nil, err
	}
	if p.Offset < 0 || (p.Offset > 0) != (p.Revision != "") || p.BaseRevision != "" && (p.SubscriptionID == "" || p.Offset != 0) {
		return nil, &rpcError{Code: -32602, Message: "invalid session view offset or revision"}
	}
	var sub *subscription
	var base timelineBase
	if p.SubscriptionID != "" {
		c.mu.Lock()
		sub = c.subscriptions[p.SubscriptionID]
		if sub == nil || sub.runtime.SessionID() != p.SessionID {
			c.mu.Unlock()
			return nil, &rpcError{Code: -32602, Message: "invalid session view subscription"}
		}
		base = sub.base
		c.mu.Unlock()
	}
	return c.withDormantRuntime(c.ctx, p.SessionID, func(runtime *core.SessionRuntime) (any, error) {
		known := p.BaseRevision
		if known != base.revision {
			known = ""
		}
		v, err := runtime.ViewSince(c.ctx, known)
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
		next, err := page.fill(v, base, known, sub != nil)
		if err != nil {
			return nil, err
		}
		if sub != nil && page.Done && next.revision != base.revision {
			c.mu.Lock()
			if c.subscriptions[p.SubscriptionID] == sub && sub.base.revision == base.revision {
				sub.base = next
			}
			c.mu.Unlock()
		}
		return page, nil
	})
}

func (page *viewPage) fill(v core.SessionView, base timelineBase, requested string, remember bool) (timelineBase, error) {
	entries := v.Entries
	next := base
	if requested != "" {
		if requested == v.Revision {
			page.ReplaceFrom = len(base.hashes)
			page.NextOffset = page.ReplaceFrom
			page.Done = true
			page.Entries = []core.TimelineEntry{}
		} else {
			var err error
			next, err = fingerprintTimeline(v)
			if err != nil {
				return timelineBase{}, err
			}
			for i, h := range next.hashes {
				if i >= len(base.hashes) || base.hashes[i] != h {
					break
				}
				page.NextOffset++
			}
			page.ReplaceFrom = page.NextOffset
		}
	}
	start := page.NextOffset
	// Reserve enough digits for the final absolute offset before adding items.
	headerPage := *page
	headerPage.NextOffset = max(start, len(entries))
	header, err := json.Marshal(&headerPage)
	if err != nil {
		return timelineBase{}, err
	}
	size := len(header)
	const max = MaxMessageBytes - 4096
	if size > max {
		return timelineBase{}, errors.New("session view exceeds maximum response size")
	}
	if page.Done {
		return next, nil
	}
	// A single large item can exceed the target, but the RPC limit is hard.
	// Small items share one page to avoid reading the whole session per batch.
	for page.NextOffset < len(entries) {
		data, err := json.Marshal(&entries[page.NextOffset])
		if err != nil {
			return timelineBase{}, err
		}
		size += len(data) + 1
		if size > max || size > viewPageTargetBytes && page.NextOffset > start {
			break
		}
		page.NextOffset++
		if size >= viewPageTargetBytes {
			break
		}
	}
	page.Done = page.NextOffset == len(entries)
	if !page.Done && page.NextOffset == start {
		return timelineBase{}, errors.New("timeline item exceeds maximum response size")
	}
	page.Entries = entries[start:page.NextOffset]

	if remember && page.Done && next.revision != v.Revision {
		return fingerprintTimeline(v)
	}
	return next, nil
}
