// Package automation admits only explicitly configured local tasks.
// The application owns the clock. No background system service is installed.
package automation

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
)

type Rule struct {
	ID, Name, Workspace, Identity, Model, Permission, Prompt, Frequency string
	Next                                                                time.Time
	Minutes                                                             int
	Budget                                                              int64
	Enabled                                                             bool
}
type Run struct {
	Reason                                                  string
	ID, RuleID, Name, Workspace, Session, Execution, Status string
	Started                                                 time.Time
}
type Catalog struct {
	Rules []Rule
	Runs  []Run
}
type Store struct{ Private *platform.PrivateStore }

type revisions struct{ rules, runs int64 }

func (s Store) read() (Catalog, revisions, error) {
	var c Catalog
	var rev revisions
	if s.Private == nil {
		return c, rev, platform.ErrVault
	}
	err := s.Private.Atomic(func(tx platform.PrivateTx) error {
		var err error
		if rev.rules, err = tx.Get("automation", "catalog", &c); err != nil {
			return err
		}
		rev.runs, err = tx.Get("automation", "runs", &c.Runs)
		return err
	})
	return c, rev, err
}
func (s Store) Load() (Catalog, int64, error) {
	c, rev, err := s.read()
	return c, rev.rules, err
}

// A claim changes the deadline and its receipt together. Checking receipts
// may touch other databases, so it runs outside the private write transaction.
func (s Store) change(edit func(*Catalog) error) error {
	for range 5 {
		c, rev, err := s.read()
		if err != nil {
			return err
		}
		beforeRules, beforeRuns := slices.Clone(c.Rules), slices.Clone(c.Runs)
		if err = edit(&c); err != nil {
			return err
		}
		rulesChanged := !slices.Equal(beforeRules, c.Rules)
		runsChanged := !slices.Equal(beforeRuns, c.Runs) || rev.runs == 0 && len(c.Runs) > 0
		if !rulesChanged && !runsChanged {
			return nil
		}
		err = s.Private.Atomic(func(tx platform.PrivateTx) error {
			if err := tx.Check("automation", "catalog", rev.rules); err != nil {
				return err
			}
			if err := tx.Check("automation", "runs", rev.runs); err != nil {
				return err
			}
			if rulesChanged || rev.runs == 0 && len(beforeRuns) > 0 {
				if _, e := tx.Put("automation", "catalog", rev.rules, Catalog{Rules: c.Rules}); e != nil {
					return e
				}
			}
			if runsChanged {
				_, e := tx.Put("automation", "runs", rev.runs, c.Runs)
				return e
			}
			return nil
		})
		if !errors.Is(err, platform.ErrStale) {
			return err
		}
	}
	return platform.ErrStale
}

func (s Store) Replace(previous, next Rule) error {
	if !next.valid() || previous.ID != next.ID || previous.Identity != next.Identity || previous.Workspace != next.Workspace {
		return errors.New("invalid schedule")
	}
	return s.change(func(c *Catalog) error {
		for i, r := range c.Rules {
			if r.ID == next.ID {
				if !r.same(previous) {
					return platform.ErrStale
				}
				c.Rules[i] = next
				return nil
			}
		}
		return platform.ErrStale
	})
}

func (r Rule) valid() bool {
	if r.ID == "" || strings.TrimSpace(r.Name) == "" || strings.TrimSpace(r.Prompt) == "" || len(r.Prompt) > 128<<10 || !filepath.IsAbs(r.Workspace) || r.Identity == "" || r.Model == "" || r.Budget <= 0 || r.Next.IsZero() {
		return false
	}
	if r.Permission != "read-only" && r.Permission != "workspace" {
		return false
	}
	switch r.Frequency {
	case "interval":
		return r.Minutes >= 1 && r.Minutes <= 525600
	case "once", "daily", "weekly":
		return true
	}
	return false
}
func (s Store) Add(r Rule) error {
	if !r.valid() {
		return errors.New("invalid schedule")
	}
	return s.change(func(c *Catalog) error {
		if slices.ContainsFunc(c.Rules, func(spec Rule) bool { return r.ID == spec.ID }) {
			return platform.ErrStale
		}
		c.Rules = append(c.Rules, r)
		return nil
	})
}
func (r Rule) same(other Rule) bool {
	if !r.Next.Equal(other.Next) {
		return false
	}
	other.Next = r.Next
	return r == other
}
func (s Store) SetEnabled(previous Rule, enabled bool, now time.Time) error {
	r := previous
	if enabled && r.Frequency == "once" && !r.Deadline().After(now) {
		return errors.New("choose Run now for an elapsed one-time schedule")
	}
	r.Enabled = enabled
	if enabled && !r.Deadline().After(now) {
		r.advance(now)
	}
	return s.Replace(previous, r)
}
func (s Store) Remove(previous Rule) error {
	return s.change(func(c *Catalog) error {
		for i, r := range c.Rules {
			if r.same(previous) {
				c.Rules = slices.Delete(c.Rules, i, i+1)
				return nil
			}
		}
		return platform.ErrStale
	})
}

// Deadline follows local wall time for calendar rules. A nonexistent time
// is skipped, and a repeated wall time denotes only one occurrence.
func (r Rule) Deadline() time.Time {
	if r.Frequency == "daily" || r.Frequency == "weekly" {
		return r.calendarAfter(time.Time{})
	}
	return r.Next.In(time.Local)
}

func (r Rule) calendarAfter(after time.Time) time.Time {
	days := 1
	if r.Frequency == "weekly" {
		days = 7
	}
	t := r.Next
	// Advance the date independently of daylight saving transitions. AddDate
	// on a local instant could normalize a missing hour and keep it forever.
	date := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	for ; ; date = date.AddDate(0, 0, days) {
		next := time.Date(date.Year(), date.Month(), date.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.Local)
		if next.After(after) && next.Day() == date.Day() && next.Hour() == t.Hour() && next.Minute() == t.Minute() {
			return next
		}
	}
}
func (r *Rule) advance(now time.Time) {
	switch r.Frequency {
	case "once":
		r.Enabled = false
	case "interval":
		step := time.Duration(r.Minutes) * time.Minute
		r.Next = now.Add(step - now.Sub(r.Next)%step)
	case "daily", "weekly":
		r.Next = r.calendarAfter(now)
	}
}
func (r Run) Active() bool {
	switch r.Status {
	case "starting", "accepted", "queued", "running", "paused", "unknown":
		return true
	}
	return false
}
func (c *Catalog) busy(id string) bool {
	n := 0
	for _, r := range c.Runs {
		if r.Active() {
			n++
			if r.RuleID == id {
				return true
			}
		}
	}
	return n >= 2
}
func (c *Catalog) record(run Run) {
	c.Runs = append([]Run{run}, c.Runs...)
	if len(c.Runs) > 100 {
		c.Runs = append(c.Runs[:100], slices.DeleteFunc(c.Runs[100:], func(r Run) bool { return !r.Active() })...)
	}
}

// claim advances the deadline and persists a unique submission identity in
// one compare-and-swap. A missed deadline is never replayed on app startup.
func (s Store) claim(now, started time.Time, manual *Rule) (Rule, Run, error) {
	var rule Rule
	var run Run
	err := s.change(func(c *Catalog) error {
		rule, run = Rule{}, Run{}
		for i := range c.Rules {
			r := &c.Rules[i]
			if !r.valid() {
				continue
			}
			if manual != nil {
				if !r.same(*manual) {
					continue
				}
			} else if !r.Enabled || r.Deadline().After(now) {
				continue
			}
			missed := manual == nil && (r.Deadline().Before(started) || now.Sub(r.Deadline()) > time.Minute)
			if !missed && c.busy(r.ID) {
				if manual != nil {
					return errors.New("another automation is still active")
				}
				continue
			}
			rule = *r
			run = Run{ID: client.ID(), RuleID: r.ID, Workspace: r.Workspace, Name: r.Name, Started: now, Status: "starting"}
			if manual == nil {
				r.advance(now)
			}
			if missed {
				run.Status = "missed"
			}
			c.record(run)
			return nil
		}
		if manual != nil {
			return platform.ErrStale
		}
		return errNoWork
	})
	return rule, run, err
}

var errNoWork = errors.New("no eligible schedule")

func (s Store) update(run Run) error {
	return s.change(func(c *Catalog) error {
		for i, r := range c.Runs {
			if r.ID == run.ID {
				if r.Status != "starting" {
					return platform.ErrStale
				}
				c.Runs[i] = run
				return nil
			}
		}
		return platform.ErrStale
	})
}

// Dispatch stops at admission. The embedded Core owns the task and all
// subsequent approvals, model retries, budget enforcement and cancellation.
func (s Store) Dispatch(ctx context.Context, host *local.Host, version string, manual *Rule, started, now time.Time) (Run, error) {
	spec, run, err := s.claim(now, started, manual)
	if errors.Is(err, errNoWork) {
		return Run{}, nil
	}
	if err != nil || run.Status == "missed" {
		return run, err
	}
	fail := func(reason string) (Run, error) {
		run.Status = "failed"
		run.Reason = reason
		return run, errors.Join(errors.New(reason), s.update(run))
	}
	if id, e := workspace.FilesystemIdentity(spec.Workspace); e != nil || id != spec.Identity {
		return fail("workspace identity changed")
	}
	peer, e := client.DialLocal(ctx, host, spec.Workspace, version)
	if e != nil {
		return fail("workspace unavailable")
	}
	defer peer.Close()
	var session client.Session
	if peer.Call(ctx, "session.create", client.Params{"modelProfile": spec.Model, "interactive": false}, &session) != nil || session.ID == "" || session.Settings.ModelProfile != spec.Model {
		return fail("model unavailable")
	}
	run.Session = session.ID
	if err := s.update(run); err != nil {
		return run, err
	}
	var permission struct{ Mode string }
	if peer.Call(ctx, "session.permission.set", client.Params{"sessionId": session.ID, "mode": spec.Permission}, &permission) != nil || permission.Mode != spec.Permission {
		return fail("permission not available")
	}
	if peer.Call(ctx, "session.setTitle", client.Params{"sessionId": session.ID, "title": spec.Name}, nil) != nil {
		return fail("could not label automation")
	}
	if err := ctx.Err(); err != nil {
		return fail("application closed before admission")
	}
	var admission struct{ ExecutionID string }
	args := client.Params{"sessionId": session.ID, "submissionId": run.ID, "input": spec.Prompt, "mode": "start_if_idle", "execution": client.Params{"token_budget": spec.Budget}}
	err = peer.Call(ctx, "turn.submit", args, &admission)
	if err != nil || admission.ExecutionID == "" {
		rec := client.Lookup(ctx, peer, client.Reference{Source: session.ID, Action: "turn.submit", ID: run.ID})
		if rec.Status != "accepted" {
			run.Status = "unknown"
			run.Reason = "admission unconfirmed · check task center"
			return run, errors.Join(errors.New("admission unconfirmed · check task center"), s.update(run))
		}
		admission.ExecutionID = rec.ExecutionID
	}
	run.Execution = admission.ExecutionID
	run.Status = "accepted"
	if err = s.update(run); err != nil && !errors.Is(err, platform.ErrStale) {
		return run, fmt.Errorf("save receipt: %w", err)
	}
	return run, nil
}

func (s Store) Reconcile(ctx context.Context, rows []local.Task, now time.Time) error {
	err := s.change(func(c *Catalog) error {
		changed := false
		for i := range c.Runs {
			r := &c.Runs[i]
			if !r.Active() || r.Status == "starting" && now.Sub(r.Started) < time.Minute {
				continue
			}
			seen := false
			if r.Execution != "" {
				for _, t := range rows {
					if t.SessionID != r.Session || t.Workspace != r.Workspace || r.Execution != t.ExecutionID {
						continue
					}
					seen = true
					if r.Status != t.Status {
						r.Status = t.Status
						r.Reason = ""
						if t.Status == "failed" {
							r.Reason = "Task failed · open the session for details"
						}
						changed = true
					}
					break
				}
			}
			if seen || now.Sub(r.Started) < time.Minute {
				continue
			}
			status := "failed"
			if r.Session != "" {
				execution, value, err := local.TaskReceipt(ctx, r.Workspace, r.Session, r.ID)
				if err != nil {
					continue
				}
				if execution == "" {
					// A request may be in flight when its sender disappears.
					// Missing evidence cannot authorize another submission.
					status = "unknown"
				} else {
					if r.Execution != "" && r.Execution != execution {
						continue
					}
					if r.Execution == "" {
						r.Execution = execution
						changed = true
					}
					status = value
				}
			}
			if status != r.Status {
				r.Status = status
				r.Reason = ""
				switch status {
				case "failed":
					r.Reason = "No successful execution receipt"
				case "unknown":
					r.Reason = "admission unconfirmed · check task center"
				}
				changed = true
			}
		}
		if !changed {
			return errNoWork
		}
		return nil
	})
	if errors.Is(err, errNoWork) {
		return nil
	}

	return err
}
