package commands

import (
	"bytes"
	"context"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/afterlune/lune/app/internal/commandlog"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func cloneInfo(info publictool.CommandInfo) publictool.CommandInfo {
	if info.ExitCode != nil {
		code := *info.ExitCode
		info.ExitCode = &code
	}
	return info
}

func owned(record Record, sessionID, executionID, agentID string) bool {
	return record.Info.ReadableBy(sessionID, executionID, agentID)
}

func (m *Manager) Read(ctx context.Context, sessionID, id, executionID, agentID string, options publictool.CommandReadOptions) (publictool.CommandOutput, error) {
	return m.read(ctx, sessionID, id, executionID, agentID, options, false)
}

// ReadStatus grants at most a read of an immutable prior foreground log.
// It does not extend command ownership, process control or terminal access.
func (m *Manager) ReadStatus(ctx context.Context, id string, options publictool.CommandReadOptions) (publictool.CommandOutput, error) {
	who := publictool.CallIdentityFromContext(ctx)
	if who.SessionID == "" || who.ExecutionID == "" || who.AgentID == "" {
		return publictool.CommandOutput{}, errors.New("command owner identity is required")
	}
	return m.read(ctx, who.SessionID, id, who.ExecutionID, who.AgentID, options, true)
}

// Manages distinguishes dispatch ownership from read authorization. A local
// handle must not be sent to an override when its owner no longer has access.
func (m *Manager) Manages(ctx context.Context, session, id string) bool {
	if session == "" || id == "" {
		return false
	}
	headers, err := m.store.CommandHeaders(ctx, storage.CommandQuery{SessionID: session, ID: id})
	return err != nil || len(headers) != 0
}

// AuthorizeControl never reads output or refreshes a worker. Dispatch
// rechecks the actual record, including any change in retained origins.
func (m *Manager) AuthorizeControl(ctx context.Context, id string, stop bool) error {
	who := publictool.CallIdentityFromContext(ctx)
	if id == "" || who.SessionID == "" || who.ExecutionID == "" || who.AgentID == "" {
		return errors.New("command and owner identity are required")
	}
	headers, err := m.store.CommandHeaders(ctx, storage.CommandQuery{SessionID: who.SessionID, ID: id})
	if err != nil {
		return err
	}
	if len(headers) != 1 || headers[0].Info.ID != id {
		return errUnreadableCommand
	}
	return authorizeRead(ctx, headers[0].Info, who.SessionID, who.ExecutionID, who.AgentID, !stop)
}

func (m *Manager) read(ctx context.Context, sessionID, id, executionID, agentID string, options publictool.CommandReadOptions, allowHistory bool) (publictool.CommandOutput, error) {
	if options.TailLines < 0 || options.TailLines > 0 && (!options.Tail || options.LimitBytes != 0 || executionID != "" || agentID != "" || allowHistory) {
		return publictool.CommandOutput{}, errors.New("line tails require a host log read")
	}
	if ctx == nil || options.Cursor < 0 || options.Tail && options.Cursor != 0 ||
		options.LimitBytes != 0 && (options.LimitBytes < utf8.UTFMax || options.LimitBytes > ReadLimit) ||
		options.Wait < 0 || options.Wait > MaxWait {
		return publictool.CommandOutput{}, errors.New("invalid command read options")
	}
	if options.Find != "" {
		if options.Tail || options.AfterRevision != 0 || options.Wait != 0 {
			return publictool.CommandOutput{}, errors.New("find reads a log snapshot without tail, after_revision or waiting")
		}
		if !utf8.ValidString(options.Find) || utf8.RuneCountInString(options.Find) > MaxFindRunes ||
			options.LimitBytes > 0 && len(options.Find) > options.LimitBytes {
			return publictool.CommandOutput{}, errors.New("find must fit the search and output limits")
		}
	}
	m.mu.Lock()
	j := m.jobs[id]
	m.mu.Unlock()
	if j != nil {
		// Ownership is immutable. Don't call host policy while holding the job lock.
		j.mu.Lock()
		info := j.record.Info
		j.mu.Unlock()
		if err := authorizeRead(ctx, info, sessionID, executionID, agentID, false); err != nil {
			return publictool.CommandOutput{}, err
		}
		j.mu.Lock()
		if options.AfterRevision != 0 && j.record.Request.Terminal == nil {
			j.mu.Unlock()
			return publictool.CommandOutput{}, errors.New("after_revision requires a terminal")
		}
		if options.Cursor > j.record.End {
			j.mu.Unlock()
			return publictool.CommandOutput{}, errors.New("command cursor exceeds output")
		}
		changed := j.changed
		wait := j.record.Info.Status.Active() && options.Wait > 0
		if wait {
			if j.record.Request.Terminal != nil {
				wait = j.record.Screen == nil || j.record.Screen.Revision == options.AfterRevision
			} else {
				_, page := retainedPage(j.record, options)
				wait = len(page) == 0
			}
		}
		j.mu.Unlock()
		if wait {
			timer := time.NewTimer(options.Wait)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return publictool.CommandOutput{}, ctx.Err()
			case <-changed:
			case <-timer.C:
			}
		}
		j.mu.Lock()
		defer j.mu.Unlock()
		if !j.record.Supervised && j.record.Info.Status.Active() {
			if err := m.store.SaveCommand(ctx, &j.record); err != nil {
				return publictool.CommandOutput{}, err
			}
		}
		return output(j.record, options)
	}
	record, err := m.store.GetCommand(ctx, sessionID, id)
	if err != nil {
		return publictool.CommandOutput{}, err
	}
	if err := authorizeRead(ctx, record.Info, sessionID, executionID, agentID, allowHistory && record.Request.Terminal == nil); err != nil {
		return publictool.CommandOutput{}, err
	}
	if options.AfterRevision != 0 && record.Request.Terminal == nil {
		return publictool.CommandOutput{}, errors.New("after_revision requires a terminal")
	}
	if err = m.refreshDetached(ctx, &record); err != nil && !errors.Is(err, publictool.ErrObservationPending) {
		return publictool.CommandOutput{}, err
	}
	return output(record, options)
}

var errUnreadableCommand = errors.New("command does not belong to this owner")

// Check the current ceiling even when resuming the same execution.
func authorizeRead(ctx context.Context, info storage.CommandMetadata, session, execution, agent string, allowHistory bool) error {
	same := info.ReadableBy(session, execution, agent)
	if same && (execution == "" || agent == "" || info.HistoryBinding == "") {
		return nil
	}
	if same || allowHistory && confirmedLog(info.Status) {
		h := publictool.InvocationHistoryFromContext(ctx)
		if ref, ok := logReference(info, h, session, agent); ok {
			allowed, err := h.Retained(ctx, []publictool.InvocationRef{ref})
			if err != nil || len(allowed) == 1 && allowed[0] {
				return err
			}
		}
	}
	return errUnreadableCommand
}

func confirmedLog(status publictool.CommandStatus) bool {
	switch status {
	case publictool.CommandSucceeded, publictool.CommandFailed, publictool.CommandCancelled, publictool.CommandTimedOut:
		return true
	default:
		return false
	}
}

func logReference(info storage.CommandMetadata, h publictool.InvocationHistory, session, agent string) (publictool.InvocationRef, bool) {
	if info.SessionID != session || info.AgentID != "lead" || agent != info.AgentID || info.Background ||
		info.HistoryBinding == "" || info.HistoryBinding != h.Binding || h.Retained == nil {
		return publictool.InvocationRef{}, false
	}
	return publictool.InvocationRef{ExecutionID: info.ExecutionID, InvocationID: info.InvocationID, Permission: info.HistoryPermission}, true
}

// A page never joins disjoint ranges. A cursor inside the gap advances
// to the first retained byte after it, reported as the page's actual cursor.
func retainedPage(record Record, options publictool.CommandReadOptions) (int64, []byte) {
	cursor := options.Cursor
	limit := options.LimitBytes
	if limit == 0 {
		limit = ReadLimit
	}
	if options.TailLines > 0 {
		// Work within the bounded retained slice. Fetching several byte pages
		// separately can mix snapshots of a running job.
		raw := record.Output
		if record.Info.Status.Active() {
			raw = raw[:commandlog.CompletePrefix(raw)]
		}
		before := bytes.TrimSuffix(raw, []byte{'\n'})
		start := 0
		for range options.TailLines {
			start = bytes.LastIndexByte(before, '\n') + 1
			if start == 0 {
				break
			}
			before = before[:start-1]
		}
		return record.End - int64(len(record.Output)-start), raw[start:]
	}
	if options.Tail {
		offset := commandlog.SuffixStart(record.Output, max(0, len(record.Output)-limit))
		cursor = record.End - int64(len(record.Output)-offset)
	}
	var raw []byte
	if cursor < int64(len(record.Head)) {
		raw = record.Head[cursor:]
	} else {
		base := record.End - int64(len(record.Output))
		cursor = max(cursor, base)
		raw = record.Output[cursor-base:]
	}
	if len(raw) > limit || record.Info.Status.Active() {
		raw = raw[:min(len(raw), limit)]
		raw = raw[:commandlog.CompletePrefix(raw)]
	}
	return cursor, raw
}

func output(record Record, options publictool.CommandReadOptions) (publictool.CommandOutput, error) {
	cursor := options.Cursor
	if record.Request.Terminal != nil {
		if cursor != 0 || options.LimitBytes != 0 || options.Find != "" {
			return publictool.CommandOutput{}, errors.New("terminal observations use after_revision, not byte offsets")
		}
		out := publictool.CommandOutput{Command: cloneInfo(record.Info.CommandInfo), Error: record.Error}
		if record.Screen != nil {
			screen := *record.Screen
			out.Output = screen.Text
			screen.Text = ""
			out.Screen = &screen
		}
		return out, nil
	}
	if cursor < 0 || cursor > record.End {
		return publictool.CommandOutput{}, errors.New("command cursor exceeds output")
	}
	var start int64
	var raw []byte
	var search *publictool.CommandSearch
	if options.Find != "" {
		start, raw, search = findPage(record, options)
	} else {
		start, raw = retainedPage(record, options)
	}
	out := publictool.CommandOutput{
		Search:  search,
		Command: cloneInfo(record.Info.CommandInfo), Error: record.Error, Output: string(raw), Truncated: record.Incomplete,
		Cursor: start, NextCursor: start + int64(len(raw)), EndCursor: record.End,
		NetworkDisabled: record.Info.Status == publictool.CommandFailed && record.Request.Sandbox.PermissionMode != "" && !record.Request.Sandbox.Network,
	}
	if !utf8.Valid(raw) {
		out.SourceBytes = bytes.Clone(raw)
		out.Output = string([]rune(out.Output))
	}
	if base := record.End - int64(len(record.Output)); base > int64(len(record.Head)) {
		out.Gap = &publictool.CommandRange{From: int64(len(record.Head)), To: base}
		out.Truncated = true
	}
	if search == nil && !options.Tail && cursor == 0 && options.LimitBytes == 0 && !record.Info.Status.Active() && out.NextCursor < record.End {
		out.PreviewTail = bytes.Clone(record.Output[max(0, len(record.Output)-commandlog.PreviewLimit):])
	}
	return out, nil
}

func (m *Manager) List(ctx context.Context, sessionID, executionID string) ([]publictool.CommandInfo, error) {
	records, err := m.store.CommandHeaders(ctx, storage.CommandQuery{SessionID: sessionID, ExecutionID: executionID})
	if err != nil {
		return nil, err
	}
	newestFirst(records)
	result := make([]publictool.CommandInfo, 0, len(records))
	for _, record := range records {
		m.mu.Lock()
		j := m.jobs[record.Info.ID]
		m.mu.Unlock()
		if j != nil {
			j.mu.Lock()
			if !sameOwner(record, j.record.header()) {
				j.mu.Unlock()
				return nil, errors.New("command ownership changed during listing")
			}
			record.Info.CommandInfo = cloneInfo(j.record.Info.CommandInfo)
			j.mu.Unlock()
		} else if record.Supervised && record.Info.Status.Active() && m.launcher != nil {
			full, err := m.load(ctx, record)
			if err != nil {
				return nil, err
			}
			if err := m.refreshDetached(ctx, &full); err != nil && !errors.Is(err, publictool.ErrObservationPending) {
				return nil, err
			}
			record.Info = full.Info
		}
		result = append(result, record.Info.CommandInfo)
	}
	return result, nil
}

// HasReadable reports whether at least one active or persisted command is
// readable by the given session, execution, and agent identity.
func (m *Manager) HasReadable(ctx context.Context, sessionID, executionID, agentID string) bool {
	if m == nil || sessionID == "" {
		return false
	}
	m.mu.Lock()
	for _, j := range m.jobs {
		j.mu.Lock()
		match := owned(j.record, sessionID, executionID, agentID)
		j.mu.Unlock()
		if match {
			m.mu.Unlock()
			return true
		}
	}
	m.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	found, err := m.store.HasReadableCommand(ctx, sessionID, executionID, agentID)
	return err == nil && found
}
