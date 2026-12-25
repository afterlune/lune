package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	internaltool "github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type delegateKey struct{}
type childKey struct{}

var errManagedChild = errors.New("managed child must be controlled through its parent")

type delegation struct {
	SessionID, ExecutionID                           string
	ParentSessionID, ParentExecutionID, InvocationID string
	RootSessionID, RootExecutionID, AgentID          string
	Depth                                            int
}

func (c *Core) RunChildTask(ctx context.Context, history json.RawMessage, settings SessionSettings, input TaskInput, maxChildren, maxDepth int) (result TaskResult, err error) {
	if ctx == nil {
		return result, errors.New("context is required")
	}
	id, ok := ctx.Value(delegateKey{}).(tool.CallIdentity)
	if !ok || id.InvocationID == "" || id.ExecutionID == "" {
		return result, errors.New("subagent requires a durable parent invocation")
	}
	limit, err := c.capPermissionMode(PermissionMode(id.PermissionMode), PermissionMode(settings.PermissionMode))
	if err != nil || string(limit) != settings.PermissionMode {
		return result, errors.New("parent permission does not allow requested subagent access")
	}
	parent, err := c.getSession(ctx, id.SessionID)
	if err != nil {
		return result, err
	}
	link := delegation{
		ParentSessionID: id.SessionID, ParentExecutionID: id.ExecutionID, InvocationID: id.InvocationID,
		RootSessionID: id.SessionID, RootExecutionID: id.ExecutionID, AgentID: "lead", Depth: 1,
	}
	if p := parent.Delegation; p != nil {
		link.RootSessionID, link.RootExecutionID, link.AgentID, link.Depth = p.RootSessionID, p.RootExecutionID, p.AgentID, p.Depth+1
	}
	link.AgentID += "/" + id.InvocationID
	if link.Depth > maxDepth {
		return result, fmt.Errorf("subagent depth limit %d reached", maxDepth)
	}
	link.SessionID, err = newID()
	if err != nil {
		return result, err
	}
	link.ExecutionID, err = newID()
	if err != nil {
		return result, err
	}
	// Reserve identity and quota together before creating the session. A replay
	// always joins this execution, even across a crash between the two writes.
	_, _, err = c.documents.MutateDocument(ctx, id.SessionID, childrenNamespace, "active", "", func(doc *storage.Document) (*storage.Document, error) {
		links, err := decodeLinks(id.SessionID, doc)
		if err != nil {
			return nil, err
		}
		if existing, ok := links[id.InvocationID]; ok {
			if existing.ParentExecutionID != id.ExecutionID {
				return nil, errManagedChild
			}
			link = existing
			return doc, nil
		}
		for _, previous := range links {
			if previous.ParentExecutionID != id.ExecutionID {
				return nil, errors.New("previous delegation cleanup is incomplete")
			}
		}
		if len(links) >= maxChildren {
			return nil, errors.New("subagent child limit reached")
		}
		links[id.InvocationID] = link
		data, err := json.Marshal(links)
		return &storage.Document{Data: data}, err
	}, nil)
	if err != nil {
		return result, err
	}
	ctx = context.WithValue(ctx, childKey{}, link)
	result, err = c.joinChild(ctx, link, history, settings, input, limit)
	c.mu.Lock()
	c.tasks.releaseChild(link)
	c.mu.Unlock()
	if result.Status == TaskPaused || (err != nil && result.Status == "") {
		return result, &internaltool.ChildPause{Cause: errors.Join(&TaskPausedError{BudgetReason: result.BudgetReason}, err)}
	}
	return result, err
}

const childrenNamespace = "core.children"

func decodeLinks(parent string, doc *storage.Document) (map[string]delegation, error) {
	links := map[string]delegation{}
	if doc != nil {
		if err := json.Unmarshal(doc.Data, &links); err != nil || links == nil {
			return nil, errManagedChild
		}
		for key, link := range links {
			if key != link.InvocationID || link.ParentSessionID != parent || link.SessionID == "" || link.SessionID == parent || link.ExecutionID == "" {
				return nil, errManagedChild
			}
		}
	}
	return links, nil
}

func (c *Core) childLinks(ctx context.Context, parent string) (map[string]delegation, error) {
	doc, _, err := c.documents.GetDocument(ctx, parent, childrenNamespace, "active")
	if err != nil {
		return nil, err
	}
	return decodeLinks(parent, doc)
}

func (c *Core) linkedSession(ctx context.Context, link delegation) (Session, error) {
	child, err := c.getSession(ctx, link.SessionID)
	if err == nil && (child.Delegation == nil || *child.Delegation != link) {
		return Session{}, errManagedChild
	}
	return child, err
}

func (c *Core) joinChild(ctx context.Context, link delegation, history json.RawMessage, settings SessionSettings, input TaskInput, limit PermissionMode) (TaskResult, error) {
	child, err := c.linkedSession(ctx, link)
	if errors.Is(err, storage.ErrNotFound) {
		child, err = c.createLinkedSession(ctx, history, settings, &link)
	}
	if err != nil {
		return TaskResult{}, err
	}
	if child.Settings.PermissionMode != string(limit) || child.Settings.ModelProfile != settings.ModelProfile {
		return TaskResult{}, errManagedChild
	}
	queued, err := c.queue.store.QueuedTurns(ctx, child.ID)
	if err != nil {
		return TaskResult{}, err
	}
	if len(queued) > 0 {
		if len(queued) != 1 || queued[0].ExecutionID != link.ExecutionID {
			return TaskResult{}, errManagedChild
		}
		if queued[0].Status == storage.QueuedTurnPaused {
			return c.ResumeTask(ctx, child.ID)
		}
		// Opening reconciles an interrupted queue before waiting for its result.
		rt, err := c.OpenSessionRuntime(ctx, child.ID)
		if err != nil {
			return TaskResult{}, err
		}
		defer rt.Close(context.Background())
		res, err := rt.WaitTurn(ctx, link.ExecutionID)
		if err == nil && res.Status == TaskPaused {
			return c.ResumeTask(ctx, child.ID)
		}
		return res, err
	}
	stored, found, err := c.queue.store.TurnResult(ctx, child.ID, link.ExecutionID)
	if err != nil {
		return TaskResult{}, err
	}
	if found {
		return TaskResult{ExecutionID: link.ExecutionID, Status: TaskStatus(stored.Status), Response: stored.Response}, nil
	}
	return c.RunTask(ctx, TaskRequest{SessionID: child.ID, Input: input, PermissionLimit: limit, NoInteractiveDecisions: true})
}

func (c *Core) checkForkChildren(ctx context.Context, saved Session) error {
	if saved.Delegation != nil {
		return errManagedChild
	}
	links, err := c.childLinks(ctx, saved.ID)
	if err != nil {
		return err
	}
	for _, link := range links {
		rec, err := c.invocations.GetToolInvocationForSession(ctx, saved.ID, link.InvocationID)
		if err != nil || rec.Status != storage.ToolInvocationCompleted {
			return errors.New("cannot fork with an unresolved child task")
		}
	}
	return nil
}

func (c *Core) runningChild(ctx context.Context, record storage.ToolInvocation) (*delegation, error) {
	if record.Status != storage.ToolInvocationRunning {
		return nil, nil
	}
	meta, _ := c.registry.ToolMetadata(record.Name)
	if !meta.Delegates {
		return nil, nil
	}
	links, err := c.childLinks(ctx, record.SessionID)
	if err != nil {
		return nil, err
	}
	link, ok := links[record.InvocationID]
	if !ok {
		return nil, nil
	}
	if link.ParentExecutionID != record.ExecutionID {
		return nil, errManagedChild
	}
	if _, err := c.linkedSession(ctx, link); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}
	return &link, nil
}

func (c *Core) cleanupTerminalChildren(ctx context.Context, parent string) error {
	links, err := c.childLinks(ctx, parent)
	if err != nil {
		return err
	}
	var execution string
	for _, link := range links {
		if link.ParentExecutionID == "" || execution != "" && link.ParentExecutionID != execution {
			return errManagedChild
		}
		execution = link.ParentExecutionID
	}
	if execution == "" {
		return nil
	}
	receipt, ok, err := c.queue.store.TurnResult(ctx, parent, execution)
	if err != nil || !ok || !storage.IsTerminal(receipt.Status) {
		return err
	}
	return c.removeChildLinks(ctx, parent, links)
}

// The parent terminal receipt is the commit point. Keep completed siblings
// available until then so takeover can collect their result without replay.
func (c *Core) cleanupChildren(ctx context.Context, parent string) error {
	links, err := c.childLinks(ctx, parent)
	if err != nil || len(links) == 0 {
		return err
	}
	return c.removeChildLinks(ctx, parent, links)
}
func (c *Core) removeChildLinks(ctx context.Context, parent string, links map[string]delegation) error {
	for _, link := range links {
		if _, err := c.linkedSession(ctx, link); errors.Is(err, storage.ErrNotFound) {
			continue
		} else if err != nil {
			return err
		}
		for _, resource := range c.resources {
			if err := resource.StopSession(ctx, link.SessionID); err != nil {
				return err
			}
		}
		if err := c.removeSessionData(ctx, link.SessionID); err != nil {
			return err
		}
		if hub := c.removeEventHub(link.SessionID, nil); hub != nil {
			hub.close()
		}
	}
	_, _, err := c.documents.MutateDocument(ctx, parent, childrenNamespace, "active", "", func(doc *storage.Document) (*storage.Document, error) {
		current, err := decodeLinks(parent, doc)
		if err != nil {
			return nil, err
		}
		if len(current) > 0 && !maps.Equal(current, links) {
			return nil, storage.ErrCheckpointConflict
		}
		return nil, nil
	}, nil)
	return err
}
