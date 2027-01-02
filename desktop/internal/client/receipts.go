package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/afterlune/lune/desktop/internal/platform"
)

// Reference is the entire on-disk record for a submission awaiting a reply.
// A window may keep the original request for an explicit retry in memory.
type Reference struct{ ID, Source, Action string }

func (r Reference) valid() bool {
	if r.Source == "" && r.Action != "review.start" || len(r.ID) != 32 {
		return false
	}
	if _, err := hex.DecodeString(r.ID); err != nil {
		return false
	}
	switch r.Action {
	case "turn.submit", "turn.replaceHistory", "turn.implementPlan", "analysis.apply", "review.start", "diagnosis.start":
		return true
	}
	return false
}

type Receipt struct {
	Reference
	Status, SessionID, ExecutionID, Mode, PermissionMode string
}

type Journal struct{ dir string }

func NewJournal(root, endpoint, workspaceKey string) Journal {
	if !filepath.IsAbs(root) || workspaceKey == "" {
		return Journal{}
	}
	digest := sha256.Sum256([]byte(endpoint + "\x00" + workspaceKey))
	return Journal{filepath.Join(root, "receipts", fmt.Sprintf("%x", digest))}
}

func (j Journal) Save(r Reference) error {
	if !r.valid() || j.dir == "" {
		return errors.New("cannot record submission identity")
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return platform.WritePrivate(filepath.Join(j.dir, r.ID+".json"), b)
}

func (j Journal) Forget(r Reference) error {
	if !r.valid() || j.dir == "" {
		return errors.New("invalid submission identity")
	}
	err := os.Remove(filepath.Join(j.dir, r.ID+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (j Journal) Pending() ([]Reference, error) {
	if j.dir == "" {
		return nil, errors.New("cannot access pending submissions")
	}
	files, err := os.ReadDir(j.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Reference
	for _, f := range files {
		if !f.Type().IsRegular() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		var ref Reference
		b, err := os.ReadFile(filepath.Join(j.dir, f.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || json.Unmarshal(b, &ref) != nil || !ref.valid() || ref.ID+".json" != f.Name() {
			return out, errors.New("unreadable submission record")
		}
		out = append(out, ref)
	}
	return out, nil
}

// Source is the receiving session for normal submissions, edits and
// applying reports. Only analysis and plan creation may change destination.
func (r Reference) accepts(session, execution string) bool {
	if session == "" || execution == "" {
		return false
	}
	switch r.Action {
	case "review.start", "diagnosis.start":
		return session != r.Source
	case "turn.implementPlan":
		return true
	default:
		return session == r.Source
	}
}

func Lookup(ctx context.Context, c Caller, r Reference) Receipt {
	out := Receipt{Reference: r, Status: "unknown"}
	var v struct{ Status, SessionID, ExecutionID string }
	p := Params{"submissionId": r.ID}
	if r.Source == "" && r.Action == "review.start" {
		p["fromDraft"] = true
	} else {
		p["sourceSessionId"] = r.Source
	}
	if err := c.Call(ctx, "turn.lookupSubmission", p, &v); err == nil {
		if v.Status == "accepted" && r.accepts(v.SessionID, v.ExecutionID) {
			out.Status, out.SessionID, out.ExecutionID = v.Status, v.SessionID, v.ExecutionID
		} else if v.Status == "unavailable" {
			out.Status = v.Status
		}
	}
	return out
}

// Submit leaves the identity on disk until the receiving window has applied
// the acknowledgement. A cancellation can race a successful RPC reply.
func (j Journal) Submit(ctx context.Context, c Caller, r Reference, p Params) (Receipt, error) {
	if err := j.Save(r); err != nil {
		return Receipt{}, err
	}
	return SubmitRecorded(ctx, c, r, p)
}

// SubmitRecorded sends a submission whose identity has already been stored
// in a window journal or a scheduled run. Only a lookup can settle a lost reply.
func SubmitRecorded(ctx context.Context, c Caller, r Reference, p Params) (Receipt, error) {
	if !r.valid() {
		return Receipt{}, errors.New("invalid submission identity")
	}
	args := make(Params, len(p)+1)
	for k, v := range p {
		args[k] = v
	}
	args["submissionId"] = r.ID
	var result submissionReply
	err := c.Call(ctx, r.Action, args, &result)
	if err == nil {
		if receipt, ok := result.receipt(r); ok {
			return receipt, nil
		}
		err = errors.New("invalid submission acknowledgement")
	}
	found := Lookup(ctx, c, r)
	if found.Status == "accepted" {
		return found, nil
	}
	return found, err
}

type submissionReply struct {
	Changed                                      *bool
	SourceSessionID                              string
	SessionID, ExecutionID, Mode, PermissionMode string
	Session                                      struct{ ID string }
	Submission                                   struct{ SessionID, ExecutionID string }
}

func (v submissionReply) receipt(r Reference) (Receipt, bool) {
	rec := Receipt{Reference: r, Status: "accepted", SessionID: v.SessionID, ExecutionID: v.ExecutionID, Mode: v.Mode, PermissionMode: v.PermissionMode}
	switch r.Action {
	case "review.start", "diagnosis.start":
		if v.SourceSessionID != "" && v.SourceSessionID != r.Source {
			return Receipt{}, false
		}
		rec.SessionID = v.Session.ID
		if r.Action == "review.start" {
			if v.Changed == nil {
				return Receipt{}, false
			}
			if !*v.Changed {
				return Receipt{Reference: r, Status: "unchanged"}, rec.SessionID == "" && rec.ExecutionID == ""
			}
		}
	case "turn.implementPlan":
		if v.Submission.SessionID != v.SessionID {
			return Receipt{}, false
		}
		rec.ExecutionID = v.Submission.ExecutionID
	case "turn.submit", "turn.replaceHistory":
		if rec.SessionID == "" {
			rec.SessionID = r.Source
		}
	}
	return rec, r.accepts(rec.SessionID, rec.ExecutionID)
}
