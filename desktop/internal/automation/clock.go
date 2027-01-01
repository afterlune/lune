package automation

import (
	"context"
	"time"

	"github.com/afterlune/lune/app/local"
)

// Recheck the wall clock periodically for sleep, clock changes and edits from
// other processes. The nearest eligible deadline always wins over this bound.
func (c Catalog) delay(now time.Time) time.Duration {
	d := 15 * time.Second
	for _, r := range c.Rules {
		if !r.Enabled || !r.valid() {
			continue
		}
		left := r.Deadline().Sub(now)
		if left <= 0 && left >= -time.Minute && c.busy(r.ID) {
			left = 5 * time.Second
		}
		d = min(d, left)
	}
	return max(0, d)
}
func (c Catalog) blocked(now time.Time) bool {
	for _, r := range c.Rules {
		if r.Enabled && !r.Deadline().After(now) && c.busy(r.ID) {
			return true
		}
	}
	return false
}
func (s Store) RunClock(ctx context.Context, dir string, host *local.Host, version string, started time.Time, wake <-chan struct{}, report func(Run, error)) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	var owner bool
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-wake:
		}
		if ctx.Err() != nil {
			return
		}
		if !owner {
			lock, err := local.TryScheduleOwner(dir)
			if err != nil {
				report(Run{}, err)
				timer.Reset(30 * time.Second)
				continue
			}
			if lock == nil {
				timer.Reset(3 * time.Second)
				continue
			}
			defer lock.Close()
			owner = true
		}
		c, _, err := s.Load()
		if err != nil {
			report(Run{}, err)
			timer.Reset(30 * time.Second)
			continue
		}
		now := time.Now()
		// A blocked deadline must be able to advance even when the dashboard
		// cannot load an unrelated workspace. Only exact receipts count.
		if c.blocked(now) {
			lookup, stop := context.WithTimeout(ctx, 3*time.Second)
			err = s.Reconcile(lookup, nil, now)
			stop()
			if err != nil {
				report(Run{}, err)
			}
		}
		if wait := c.delay(now); wait > 0 {
			timer.Reset(wait)
			continue
		}
		admit, cancel := context.WithTimeout(ctx, 45*time.Second)
		run, err := s.Dispatch(admit, host, version, nil, started, now)
		cancel()
		if run.ID != "" || err != nil {
			report(run, err)
		}
		delay := time.Duration(0)
		if err != nil || run.ID == "" {
			delay = 3 * time.Second
		}
		timer.Reset(delay)
	}
}
