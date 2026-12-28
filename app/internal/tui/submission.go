package tui

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/afterlune/lune/app/extensions/workflow/plan"
	"github.com/afterlune/lune/app/internal/filelock"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/storage"
)

// This is a client draft, never a second execution queue. Keep only user
// text, not expanded files, resolved credentials, or execution permissions.
type pendingSubmission struct {
	ID, Source    string
	Origin        string `json:",omitempty"`
	Digest        []byte
	Text          string
	Planning      bool
	PlanExecution string
	Mode          plan.ImplementationMode
	path          string
	lock          *filelock.FileLock
}

func (m *tuiModel) stageSubmission(p *pendingSubmission) error {
	p.ID = rand.Text()
	if p.Source == "" {
		p.Source = m.sessionID
	}
	if m.pendingDir == "" {
		return nil
	}
	if err := os.MkdirAll(m.pendingDir, 0700); err != nil {
		return err
	}
	p.path = filepath.Join(m.pendingDir, p.ID+".json")
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	p.lock, err = filelock.AcquireFileLock(p.path + ".lock")
	if err != nil {
		return err
	}
	temp := p.path + ".tmp"
	file, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		p.release()
		return err
	}
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err == nil {
		err = os.Rename(temp, p.path)
	}
	if err != nil {
		_ = os.Remove(temp)
		p.release()
		return err
	}
	return nil
}

func (p *pendingSubmission) release() {
	if p == nil || p.lock == nil {
		return
	}
	_ = p.lock.Close()
	// The owner can remove a lock only after the draft is no longer discoverable.
	if _, err := os.Stat(p.path); errors.Is(err, os.ErrNotExist) {
		_ = os.Remove(p.path + ".lock")
	}
}

func (p *pendingSubmission) acknowledged() {
	if p == nil || p.path == "" {
		return
	}
	if err := os.Remove(p.path); err == nil {
		_ = os.Remove(p.path + ".lock")
	}
}

func (m *tuiModel) prepareInput(text string, req *core.TurnRequest, planning bool) (*pendingSubmission, error) {
	raw, err := json.Marshal([]any{"tui", m.sessionID, req.Input.Raw, req.Extensions, req.PermissionMode})
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(raw)
	p := &pendingSubmission{Text: text, Digest: digest[:], Planning: planning}
	if err = m.stageSubmission(p); err != nil {
		return nil, err
	}
	req.SubmissionID, req.SubmissionDigest = p.ID, p.Digest
	return p, nil
}

// Reconnect by receipt, without reissuing the original operation. An explicit
// session selector must never pick up another session's draft.
func recoverSubmission(ctx context.Context, c *core.Core, dir, selected string) (*pendingSubmission, string, error) {
	if dir == "" {
		return nil, selected, nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, selected, nil
	}
	if err != nil {
		return nil, selected, err
	}
	var problem error
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		lock, err := filelock.AcquireFileLock(path + ".lock")
		if errors.Is(err, filelock.ErrFileLockInUse) {
			continue
		}
		if err != nil {
			return nil, selected, err
		}
		p := &pendingSubmission{path: path, lock: lock}
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			p.release()
			continue
		}
		if err != nil || json.Unmarshal(data, p) != nil || entry.Name() != p.ID+".json" || p.Source == "" || len(p.Digest) != sha256.Size {
			p.release()
			problem = errors.New("could not read pending submission")
			continue
		}
		if selected != "" && selected != p.Source && selected != p.Origin {
			p.release()
			continue
		}
		sub, found, err := c.LookupSubmission(ctx, p.Source, p.ID, p.Digest)
		if err != nil {
			p.release()
			problem = err
			continue
		}
		target := p.Source
		if p.Origin != "" {
			target = p.Origin
		}
		if found {
			target = p.Source
			if sub.SessionID != "" {
				target = sub.SessionID
			}
			p.Text, p.PlanExecution = "", ""
		}
		if !found && target == storage.DraftScope(c.Workspace()) {
			return p, "", problem
		}
		if _, err := c.SessionMetadata(ctx, target); err != nil {
			p.release()
			problem = err
			continue
		}
		return p, target, problem
	}
	return nil, selected, problem
}

func (m *tuiModel) restoreSubmission(ctx context.Context, p *pendingSubmission) error {
	if p == nil {
		return nil
	}
	switch {
	case p.PlanExecution != "":
		result, ok, err := m.client.TurnResult(ctx, p.Source, p.PlanExecution)
		if err != nil {
			return err
		}
		proposed := plan.Extract(result.Response)
		if !ok || proposed == nil {
			return errors.New("original plan unavailable")
		}
		m.activePlanReview = &ActivePlanReview{ExecutionID: p.PlanExecution, Text: proposed.Text}
		if p.Mode == plan.ImplementNewContext {
			m.activePlanReview.Selected = 1
		}
		m.planMode = true
		m.addSystemEntry("Plan was not submitted. Confirm before starting it.")
	case p.Text != "":
		m.input.composer.SetValue(p.Text)
		m.planMode = p.Planning
		m.addSystemEntry("Unsent draft restored. Review it before sending.")
	default:
		m.addSystemEntry("Reconnected to the accepted submission.")
	}
	p.acknowledged()
	return nil
}
