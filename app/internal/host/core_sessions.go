package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func (c *Core) CreateSession(ctx context.Context, history json.RawMessage) (Session, error) {
	return c.CreateSessionWithSettings(ctx, history, SessionSettings{})
}

// CreateSessionWithSettings validates the complete draft before publishing it.
func (c *Core) CreateSessionWithSettings(ctx context.Context, history json.RawMessage, settings SessionSettings) (Session, error) {
	if c == nil || ctx == nil {
		return Session{}, errors.New("core and context are required")
	}
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return Session{}, errors.New("core is closing or closed")
	}
	c.sessionOps.Add(1)
	c.mu.Unlock()
	defer c.sessionOps.Done()
	settings, err := c.normalizeSessionSettings(settings)
	if err != nil {
		return Session{}, err
	}
	return c.createLinkedSession(ctx, history, settings, nil)
}
func (c *Core) createLinkedSession(ctx context.Context, history json.RawMessage, settings SessionSettings, link *delegation) (Session, error) {
	saved, err := c.prepareSession(history, settings, link)
	if err != nil {
		return Session{}, err
	}
	return c.persistNewSession(ctx, saved)
}

func (c *Core) persistNewSession(ctx context.Context, saved Session) (Session, error) {
	snapshot, err := sessionSnapshot(saved)
	if err != nil {
		return Session{}, err
	}
	if err := c.sessions.Create(ctx, snapshot); err != nil {
		return Session{}, err
	}
	return saved, nil
}

func (c *Core) prepareSession(history json.RawMessage, settings SessionSettings, link *delegation) (Session, error) {
	if len(history) == 0 {
		history = json.RawMessage("null")
	}

	if !json.Valid(history) {
		return Session{}, errors.New("session history must be valid JSON")
	}
	if hasProviderContinuation(history) {
		return Session{}, errors.New("session history cannot contain provider continuation state")
	}
	var id string
	if link != nil {
		id = link.SessionID
	} else {
		var err error
		id, err = newID()
		if err != nil {
			return Session{}, err
		}
	}
	wsID, err := c.observedWorkspaceIdentity()
	if err != nil {
		return Session{}, err
	}
	saved := Session{
		Delegation: link, ID: id, Workspace: c.workspace, WorkspaceIdentity: wsID, UpdatedAt: time.Now(), DataVersion: CurrentSessionDataVersion,
		Settings: settings, AgentUsage: map[string]UsageTotals{}, AgentUsageComplete: true,
		History: append(json.RawMessage(nil), history...),
	}
	return saved, nil
}

func (c *Core) LatestSession(ctx context.Context) (Session, bool, error) {
	if c == nil || ctx == nil {
		return Session{}, false, errors.New("core and context are required")
	}
	snapshot, err := c.sessions.Latest(ctx, c.workspace)
	if err != nil || snapshot == nil {
		return Session{}, false, err
	}
	saved, err := c.decodeSession(ctx, *snapshot)
	return publicSession(saved), err == nil, err
}

func (c *Core) ListSessions(ctx context.Context, limit int, includeArchived bool) ([]Session, error) {
	if c == nil || ctx == nil {
		return nil, errors.New("core and context are required")
	}
	snapshots, err := c.sessions.List(ctx, c.workspace, limit, includeArchived)
	if err != nil {
		return nil, err
	}
	sessions := make([]Session, 0, len(snapshots))
	for _, snapshot := range snapshots {
		saved, err := c.decodeSession(ctx, snapshot)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, publicSession(saved))
	}
	return sessions, nil
}

// ListSessionPage returns a page of sessions ordered from newest to oldest.
func (c *Core) ListSessionPage(ctx context.Context, offset, limit int, includeArchived bool) ([]Session, error) {
	if c == nil || ctx == nil {
		return nil, errors.New("core and context are required")
	}
	snapshots, err := c.sessions.ListPage(ctx, c.workspace, offset, limit, includeArchived)
	if err != nil {
		return nil, err
	}
	sessions := make([]Session, 0, len(snapshots))
	for _, snapshot := range snapshots {
		saved, err := c.decodeSession(ctx, snapshot)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, publicSession(saved))
	}
	return sessions, nil
}

// ListSessionIndex returns all session metadata from one consistent database
// query without decoding or returning conversation histories.
func (c *Core) ListSessionIndex(ctx context.Context, includeArchived bool) ([]SessionIndexEntry, error) {
	if c == nil || ctx == nil {
		return nil, errors.New("core and context are required")
	}
	entries, err := c.sessions.ListIndex(ctx, c.workspace, includeArchived)
	if err != nil {
		return nil, err
	}
	result := make([]SessionIndexEntry, 0, len(entries))
	for _, entry := range entries {
		result = append(result, SessionIndexEntry{
			ID: entry.ID, UpdatedAt: entry.UpdatedAt, Title: entry.Title, Archived: entry.Archived,
			RequiresRebind: c.sessionRequiresRebind(entry.WorkspaceIdentity),
		})
	}
	return result, nil
}

func (c *Core) SetSessionTitle(ctx context.Context, sessionID, title string) error {
	if c == nil || ctx == nil || sessionID == "" {
		return errors.New("core, context, and session id are required")
	}
	title = strings.TrimSpace(title)
	if utf8.RuneCountInString(title) > 120 {
		return errors.New("session title must be at most 120 characters")
	}
	return c.withSessionLock(sessionID, func() error {
		return c.sessions.UpdateTitle(ctx, sessionID, c.workspace, title)
	})
}

func (c *Core) SetSessionArchived(ctx context.Context, sessionID string, archived bool) error {
	if c == nil || ctx == nil || sessionID == "" {
		return errors.New("core, context, and session id are required")
	}
	return c.withSessionLock(sessionID, func() error {
		return c.sessions.SetArchived(ctx, sessionID, c.workspace, archived)
	})
}

func (c *Core) DeleteSession(ctx context.Context, sessionID string) error {
	if c == nil || ctx == nil || sessionID == "" {
		return errors.New("core, context, and session id are required")
	}
	return c.withSessionLock(sessionID, func() error {
		return c.deleteSessionOwned(ctx, sessionID)
	})
}

func (c *Core) deleteSessionOwned(ctx context.Context, sessionID string) error {
	leave, err := c.queue.inboxes.enter(ctx, sessionID)
	if err != nil {
		return err
	}
	defer leave()
	closed, running, draining := c.sessionActivity(sessionID)
	if closed {
		return errors.New("core is closed")
	}
	if running {
		return errors.New("cannot delete a session while its task is running")
	}
	if draining {
		queued, err := c.queue.store.QueuedTurns(ctx, sessionID)
		if err != nil {
			return err
		}
		// Opening an idle runtime also schedules a drain. Only actual queued
		// work can race with deletion; an empty drain owns no session work.
		if len(queued) > 0 {
			return errors.New("cannot delete a session while queued work is starting")
		}
	}
	queuedTurns, err := c.queue.store.QueuedTurns(ctx, sessionID)
	if err != nil {
		return err
	}
	if err := c.removeSessionData(ctx, sessionID, nil); err != nil {
		return err
	}
	for _, queued := range queuedTurns {
		c.resolveTurnWaiter(sessionID, queued.ExecutionID, errors.New("session was deleted before the turn started"))
	}
	return nil
}

func (c *Core) RewindSession(ctx context.Context, sessionID string, userTurns int) (int, error) {
	return c.RewindSessionIfCurrent(ctx, sessionID, userTurns, "")
}

// RewindSessionIfCurrent checks the preview's history digest before changing it.
func (c *Core) RewindSessionIfCurrent(ctx context.Context, sessionID string, userTurns int, digest string) (int, error) {
	if c == nil || ctx == nil || sessionID == "" {
		return 0, errors.New("core, context, and session id are required")
	}
	if userTurns <= 0 {
		return 0, errors.New("rewind count must be greater than zero")
	}
	var removed int
	err := c.withSessionLock(sessionID, func() error {
		var err error
		removed, err = c.rewindSessionOwned(ctx, sessionID, userTurns, digest)
		return err
	})
	return removed, err
}

func (c *Core) rewindSessionOwned(ctx context.Context, sessionID string, userTurns int, digest string) (int, error) {
	leave, err := c.queue.inboxes.enter(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	defer leave()
	if err := c.requireIdleHistoryLocked(ctx, sessionID); err != nil {
		return 0, err
	}
	saved, err := c.getSession(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	if digest != "" && digest != fmt.Sprintf("%x", sha256.Sum256(saved.History)) {
		return 0, errors.New("session history changed; preview the rewind again")
	}
	encoded, removed, err := rewoundHistory(saved.History, userTurns)
	if err != nil {
		return 0, err
	}
	if removed == 0 {
		return 0, nil
	}
	if err := c.sessions.UpdateHistory(ctx, sessionID, c.workspace, encoded); err != nil {
		return 0, err
	}
	return removed, nil
}

func (c *Core) GetSession(ctx context.Context, id string) (Session, error) {
	saved, err := c.getSession(ctx, id)
	return publicSession(saved), err
}

// publicSession hides provider-native continuation state from public session
// snapshots; that state stays in the stored model context.
func publicSession(saved Session) Session {
	saved.Delegation = nil
	saved.ContextEstimate = compactedEstimate(saved)
	if bytes.Contains(saved.ModelContext, []byte(`"provider_context"`)) && hasProviderContinuation(saved.ModelContext) {
		saved.ModelContext = nil
		saved.ModelContextKey = ""
	}
	return saved
}

func compactedEstimate(saved Session) int64 {
	if len(saved.AgentContext) == 0 {
		return 0
	}
	var state agentloop.ConversationState
	if json.Unmarshal(saved.AgentContext, &state) != nil || !state.LastRequest.Compacted {
		return 0
	}
	snapshot := state.LastRequest.Compaction
	if snapshot == nil {
		return 0
	}
	for i := len(saved.UsageRequests) - 1; i >= 0; i-- {
		r := saved.UsageRequests[i]
		if (r.Purpose != "" && r.Purpose != UsagePurposeMain) || (r.AgentID != "" && r.AgentID != "lead") ||
			(r.Usage.InputTokens <= 0 && r.EstimatedInputTokens <= 0) {
			continue
		}
		// Inline compaction replaces the very input measured by this request.
		if r.Request > snapshot.Through && (state.LastRequest.ID == "" || r.RequestID != state.LastRequest.ID) {
			return 0
		}
		break
	}
	return snapshot.Tokens
}

func hasProviderContinuation(history json.RawMessage) bool {
	// Fast path for histories without provider state.
	if !bytes.Contains(history, []byte("provider_context")) && !bytes.Contains(history, []byte(`\u`)) {
		return false
	}
	// The input is independently validated elsewhere. Decode each header
	// separately so an unrelated item cannot mask a continuation.
	var raw []json.RawMessage
	if json.Unmarshal(history, &raw) != nil {
		return false
	}
	for _, item := range raw {
		var header struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(item, &header) == nil && header.Type == "provider_context" {
			return true
		}
	}
	return false
}

func (c *Core) getSession(ctx context.Context, id string) (Session, error) {
	if c == nil || ctx == nil || id == "" {
		return Session{}, errors.New("core, context, and session id are required")
	}
	snapshot, err := c.sessions.Get(ctx, id, c.workspace)
	if err != nil {
		return Session{}, err
	}
	return c.decodeSession(ctx, *snapshot)
}

func (c *Core) requireIdleHistoryLocked(ctx context.Context, sessionID string) error {
	closed, running, _ := c.sessionActivity(sessionID)
	if closed {
		return errors.New("core is closed")
	}
	if running {
		return errors.New("cannot change history for a session while its task is running")
	}
	queued, err := c.queue.store.QueuedTurns(ctx, sessionID)
	if err != nil {
		return err
	}
	if len(queued) > 0 {
		return errors.New("cannot change history for a session while turns are queued")
	}
	if c.checkpoints.Store == nil {
		return nil
	}
	pending, err := c.hasPending(ctx, sessionID)
	if err != nil {
		return err
	}
	if pending {
		return errors.New("cannot change history for a session while a task is paused")
	}
	return nil
}

func (c *Core) SetSessionHistory(ctx context.Context, id string, history json.RawMessage) error {
	if c == nil || ctx == nil || id == "" {
		return errors.New("core, context, and session id are required")
	}
	if len(history) == 0 || !json.Valid(history) {
		return errors.New("session history must be valid JSON")
	}
	if hasProviderContinuation(history) {
		return errors.New("session history cannot contain provider continuation state")
	}
	if _, err := modelruntime.NewResponseInput(history); err != nil {
		return err
	}
	return c.withSessionLock(id, func() error {
		leave, err := c.queue.inboxes.enter(ctx, id)
		if err != nil {
			return err
		}
		defer leave()
		if err := c.requireIdleHistoryLocked(ctx, id); err != nil {
			return err
		}
		return c.sessions.UpdateHistory(ctx, id, c.workspace, history)
	})
}

func (c *Core) setSessionConversation(ctx context.Context, id string, transcript, modelContext *model.ResponseInput, contextKey string, agentContext json.RawMessage) error {
	if c == nil || ctx == nil || id == "" {
		return errors.New("core, context, and session id are required")
	}
	if transcript == nil {
		transcript = model.NewResponseInputItems()
	}
	transcriptJSON, err := json.Marshal(transcript)
	if err != nil {
		return fmt.Errorf("encode session transcript: %w", err)
	}
	var contextJSON json.RawMessage = json.RawMessage("null")
	contextKeyToSave := contextKey
	if modelContext != nil {
		contextJSON, err = json.Marshal(modelContext)
		if err != nil {
			return fmt.Errorf("encode provider model context: %w", err)
		}
		if bytes.Equal(contextJSON, transcriptJSON) {
			// Avoid storing the same potentially large inline image payload twice.
			// A task rebuilds this provider context from History when it is absent.
			contextJSON = json.RawMessage("null")
			contextKeyToSave = ""
		}
	}
	return c.sessions.UpdateConversation(ctx, id, c.workspace, transcriptJSON, contextJSON, contextKeyToSave, agentContext)
}

// The root lease and inbox prevent new child admissions. Verify both sides
// of each link, then fence the observed tree and checkpoints in one commit.
// Only receipt-driven reclamation may stop a managed child's resources.
func (c *Core) removeSessionData(ctx context.Context, root string, owner *delegation) error {
	seen := make(map[string]bool)
	var targets []storage.SessionDeletion
	var visit func(string, *delegation) error
	visit = func(id string, want *delegation) error {
		if seen[id] {
			return errManagedChild
		}
		seen[id] = true
		saved, err := c.sessionHeader(ctx, id)
		if want != nil && errors.Is(err, storage.ErrNotFound) {
			// The parent reserves the link before creating the child.
			return nil
		}
		if err != nil {
			return err
		}
		if (saved.Delegation == nil) != (want == nil) || want != nil && *saved.Delegation != *want {
			return errManagedChild
		}
		target := storage.SessionDeletion{ID: id}
		if want != nil {
			if _, running, _ := c.sessionActivity(id); running {
				return storage.ErrSessionInUse
			}
			target.Delegation, err = json.Marshal(want)
			if err != nil {
				return err
			}
		}
		if owner != nil {
			for _, resource := range c.resources {
				if err := resource.StopSession(ctx, id); err != nil {
					return err
				}
			}
		}
		if err := c.requireIdleResources(ctx, id); err != nil {
			return err
		}
		cp, err := c.checkpoints.checkpointIdentity(ctx, id)
		if err == nil {
			target.ExecutionID, target.Revision = cp.ExecutionID, cp.Revision
		} else if !errors.Is(err, storage.ErrCheckpointNotFound) {
			return err
		}
		doc, _, err := c.documents.GetDocument(ctx, id, storage.ChildrenNamespace, storage.ActiveChildren)
		if err != nil {
			return err
		}
		if doc != nil {
			target.Children = doc.Data
			links, err := decodeLinks(id, doc)
			if err != nil {
				return err
			}
			for _, link := range links {
				if err := visit(link.SessionID, &link); err != nil {
					return err
				}
			}
		}
		targets = append(targets, target)
		return nil
	}
	if err := visit(root, owner); err != nil || len(targets) == 0 {
		return err
	}
	deleted, err := c.sessions.Delete(ctx, c.workspace, targets...)
	if err != nil {
		return err
	}
	if !deleted {
		return storage.ErrCheckpointConflict
	}
	for _, target := range targets {
		if hub := c.removeEventHub(target.ID); hub != nil {
			hub.close()
		}
	}
	return nil
}

// SessionMetadata reads settings and usage without exposing conversation data.
func (c *Core) SessionMetadata(ctx context.Context, id string) (Session, error) {
	if c == nil || ctx == nil || id == "" {
		return Session{}, errors.New("core, context, and session id are required")
	}
	saved, err := c.sessionHeader(ctx, id)
	if err != nil {
		return Session{}, err
	}
	saved = publicSession(saved)
	saved.History, saved.Origins, saved.ModelContext, saved.AgentContext = nil, nil, nil, nil
	saved.ModelContextKey = ""
	return saved, nil
}

func (c *Core) requireIdleResources(ctx context.Context, id string) error {
	for _, resource := range c.resources {
		if err := resource.RequireIdle(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// RestoreSessionResources follows existing workers under a session lease.
// It does not drain turns, consume approvals or resume the model.
func (c *Core) RestoreSessionResources(ctx context.Context, id string) (err error) {
	if err = c.beginSessionOpen(ctx, id, openReadOnly); err != nil {
		return err
	}
	defer c.sessionOps.Done()
	defer func() { err = errors.Join(err, c.releaseSessionLock(context.WithoutCancel(ctx), id)) }()
	saved, err := c.sessionHeader(ctx, id)
	if err != nil {
		return err
	}
	if err = c.verifySessionWorkspaceIdentity(saved); err != nil {
		return err
	}
	for _, resource := range c.resources {
		if err = resource.RestoreSession(ctx, id); err != nil {
			return err
		}
	}
	// A crash after the terminal commit can leave workers attached to a
	// retained checkpoint. Do not start a queue drain just to reclaim them.
	cp, err := c.checkpoints.checkpointIdentity(ctx, id)
	if errors.Is(err, storage.ErrCheckpointNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	receipt, ok, err := c.queue.store.TurnResult(ctx, id, cp.ExecutionID)
	if err != nil || !ok || !storage.IsTerminal(receipt.Status) {
		return err
	}
	return c.finishExecutionResources(ctx, id, cp.ExecutionID)
}
