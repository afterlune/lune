package commands

import (
	"context"
	"errors"
	"time"
	"unicode/utf8"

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
	if ctx == nil || options.Cursor < 0 || options.Wait < 0 || options.Wait > MaxWait {
		return publictool.CommandOutput{}, errors.New("invalid command read options")
	}
	m.mu.Lock()
	j := m.jobs[id]
	m.mu.Unlock()
	if j != nil {
		j.mu.Lock()
		if !owned(j.record, sessionID, executionID, agentID) {
			j.mu.Unlock()
			return publictool.CommandOutput{}, errors.New("command does not belong to this owner")
		}
		if options.AfterRevision != 0 && j.record.Request.Terminal == nil {
			j.mu.Unlock()
			return publictool.CommandOutput{}, errors.New("after_revision requires a terminal")
		}
		if options.Cursor > j.record.End {
			j.mu.Unlock()
			return publictool.CommandOutput{}, errors.New("command cursor exceeds output")
		}
		changed := j.changed
		unchanged := pageEnd(j.record, options.Cursor) == options.Cursor
		if j.record.Request.Terminal != nil {
			unchanged = j.record.Screen == nil || j.record.Screen.Revision == options.AfterRevision
		}
		wait := j.record.Info.Status.Active() && options.Wait > 0 && unchanged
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
		return output(j.record, options.Cursor)
	}
	record, err := m.store.GetCommand(ctx, sessionID, id)
	if err != nil {
		return publictool.CommandOutput{}, err
	}
	if !owned(record, sessionID, executionID, agentID) {
		return publictool.CommandOutput{}, errors.New("command does not belong to this owner")
	}
	if options.AfterRevision != 0 && record.Request.Terminal == nil {
		return publictool.CommandOutput{}, errors.New("after_revision requires a terminal")
	}
	if err = m.refreshDetached(ctx, &record); err != nil && !errors.Is(err, publictool.ErrObservationPending) {
		return publictool.CommandOutput{}, err
	}
	return output(record, options.Cursor)
}

// pageEnd returns a byte offset. Hold back an incomplete rune until the next
// page or write. At EOF invalid input must still advance the cursor.
func pageEnd(record Record, cursor int64) int64 {
	end := min(cursor+ReadLimit, record.End)
	if end == record.End && !record.Info.Status.Active() {
		return end
	}
	base := record.End - int64(len(record.Output))
	start := max(base, cursor)
	for i := end - 1; i >= start && end-i < utf8.UTFMax; i-- {
		if utf8.RuneStart(record.Output[i-base]) {
			if !utf8.FullRune(record.Output[i-base : end-base]) {
				return i
			}
			break
		}
	}
	return end
}

func output(record Record, cursor int64) (publictool.CommandOutput, error) {
	if record.Request.Terminal != nil {
		if cursor != 0 {
			return publictool.CommandOutput{}, errors.New("terminal observations use after_revision, not byte offsets")
		}
		out := publictool.CommandOutput{Command: cloneInfo(record.Info), Error: record.Error}
		if record.Screen != nil {
			screen := *record.Screen
			out.Output = screen.Text
			screen.Text = ""
			out.Screen = &screen
		}
		return out, nil
	}
	if cursor > record.End {
		return publictool.CommandOutput{}, errors.New("command cursor exceeds output")
	}
	base := record.End - int64(len(record.Output))
	truncated := cursor < base
	if truncated {
		cursor = base
	}
	end := pageEnd(record, cursor)
	// A failed process may have failed for any reason. Report the actual
	// boundary without inferring denial from untrusted stderr or replaying it.
	offlineFailure := record.Info.Status == publictool.CommandFailed && record.Request.Sandbox.PermissionMode != "" && !record.Request.Sandbox.Network
	raw := record.Output[cursor-base : end-base]
	body := string(raw)
	var source []byte
	if !utf8.Valid(raw) {
		source = append([]byte(nil), raw...)
		body = string([]rune(body))
	}
	return publictool.CommandOutput{SourceBytes: source, NetworkDisabled: offlineFailure, Command: cloneInfo(record.Info), Output: body, Cursor: cursor, NextCursor: end, EndCursor: record.End, Truncated: truncated, Error: record.Error}, nil
}

func (m *Manager) List(ctx context.Context, sessionID, executionID string) ([]publictool.CommandInfo, error) {
	records, err := m.store.CommandHeaders(ctx, storage.CommandQuery{SessionID: sessionID, ExecutionID: executionID})
	if err != nil {
		return nil, err
	}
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
			record.Info = cloneInfo(j.record.Info)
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
		result = append(result, record.Info)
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
