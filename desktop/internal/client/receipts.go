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
		if v.Status == "accepted" && v.SessionID != "" && v.ExecutionID != "" && (r.Action != "turn.submit" || v.SessionID == r.Source) {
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
	args := make(Params, len(p)+1)
	for k, v := range p {
		args[k] = v
	}
	args["submissionId"] = r.ID
	var result struct {
		Changed                                      *bool
		SessionID, ExecutionID, Mode, PermissionMode string
		Session                                      struct{ ID string }
	}
	err := c.Call(ctx, r.Action, args, &result)
	if result.Session.ID != "" {
		result.SessionID = result.Session.ID
	}
	if result.SessionID == "" {
		result.SessionID = r.Source
	}
	if err == nil && r.Action == "turn.submit" && (result.ExecutionID == "" || result.SessionID != r.Source) {
		err = errors.New("invalid submission acknowledgement")
	}
	if err != nil {
		found := Lookup(ctx, c, r)
		if found.Status != "accepted" {
			return found, err
		}
		return found, nil
	}
	rec := Receipt{Reference: r, Status: "accepted", SessionID: result.SessionID, ExecutionID: result.ExecutionID, Mode: result.Mode, PermissionMode: result.PermissionMode}
	if r.Action == "review.start" && result.Changed != nil && !*result.Changed {
		rec.Status = "unchanged"
	}
	return rec, nil
}
