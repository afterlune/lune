package workbench

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/automation"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

type taskUpdates struct {
	rows               *ui.Signal[[]local.Task]
	problem            *ui.Signal[string]
	start              time.Time
	active             *ui.Signal[bool]
	again, initialized bool
	seen               map[string]string
	unreadSessions     *ui.Signal[map[string]bool]
	live               *ui.Signal[map[string]local.Task]
	count              *ui.Signal[int]
	alerts             map[string]*mygo.Notification
}

func newTaskUpdates() taskUpdates {
	return taskUpdates{active: ui.NewSignal(false), rows: ui.NewSignalFunc[[]local.Task](nil, slices.Equal), problem: ui.NewSignal(""), unreadSessions: ui.NewSignalFunc(map[string]bool{}, maps.Equal), live: ui.NewSignalFunc(map[string]local.Task{}, maps.Equal), count: ui.NewSignal(0), alerts: map[string]*mygo.Notification{}}
}
func noticeKey(dir, id string) string { return dir + "\x00" + id }
func (w *Window) unread(dir, id string) bool {
	ids := w.updates.unreadSessions.Get()
	if id != "" {
		return ids[noticeKey(dir, id)]
	}
	for key := range ids {
		if strings.HasPrefix(key, noticeKey(dir, "")) {
			return true
		}
	}
	return false
}
func (w *Window) markRead() {
	k := noticeKey(w.target.dir, w.selected.Peek())
	if !w.updates.unreadSessions.Peek()[k] {
		return
	}
	ids := maps.Clone(w.updates.unreadSessions.Peek())
	delete(ids, k)
	w.updates.unreadSessions.Set(ids)
	if a := w.updates.alerts[k]; a != nil {
		a.Close()
		delete(w.updates.alerts, k)
	}
}
func (w *Window) closeAlerts() {
	for k, n := range w.updates.alerts {
		n.Close()
		delete(w.updates.alerts, k)
	}
}

func (w *Window) startServices() {
	if w.ui == nil || w.desktop.window == nil || !w.updates.start.IsZero() {
		return
	}
	w.updates.start = time.Now()
	w.ui.Post(func() {
		if w.life.Err() != nil {
			return
		}
		w.startClock()
		w.updateTasks(true)
	})
}
func (w *Window) updateTasks(periodic bool) {
	if w.bundle.Core == nil || w.life.Err() != nil {
		return
	}
	if periodic {
		delay := 30 * time.Second
		if w.updates.count.Peek() > 0 {
			delay = 6 * time.Second
		}
		w.ui.After(delay, func() { w.updateTasks(true) })
	}
	if w.updates.active.Peek() {
		w.updates.again = true
		return
	}
	w.updates.active.Set(true)
	ctx, cancel := context.WithTimeout(w.life, 6*time.Second)
	w.jobWorkers.Add(1)
	go func() {
		defer w.jobWorkers.Done()
		defer cancel()
		tasks, err := w.bundle.Core.Tasks(ctx)
		var reconcileErr error
		if w.private != nil && ctx.Err() == nil {
			reconcileErr = (automation.Store{Private: w.private}).Reconcile(ctx, tasks, time.Now())
		}
		w.post(w.life, func() {
			w.updates.active.Set(false)
			missing, partial := err.(local.UnavailableWorkspaces)
			if err == nil || partial {
				problem := ""
				if partial {
					problem = tr("Cannot read tasks for") + " " + strings.Join(missing, ", ")
				}
				w.updates.problem.Set(problem)
				w.observeTasks(tasks, missing...)
			} else {
				w.updates.problem.Set(tr("Task refresh failed · retry to update the list"))
			}
			if reconcileErr != nil {
				w.recoveryError(reconcileErr)
			}
			if w.updates.again {
				w.updates.again = false
				w.updateTasks(false)
			}
		})
	}()
}
func (w *Window) observeTasks(tasks []local.Task, missing ...string) {
	u := &w.updates
	live := map[string]local.Task{}
	seen := map[string]string{}
	// A momentarily unreadable database must not generate a second batch
	// of completion notifications when it returns.
	for key, status := range u.seen {
		dir, _, _ := strings.Cut(key, "\x00")
		if slices.Contains(missing, dir) {
			seen[key] = status
		}
	}
	unread := maps.Clone(u.unreadSessions.Peek())
	active := 0
	for _, row := range tasks {
		k := noticeKey(row.Workspace, row.SessionID)
		identity := k + "\x00" + row.ExecutionID
		state := row.Status + "/" + row.Waiting
		seen[identity] = state
		if _, ok := live[k]; !ok {
			live[k] = row
		}
		if row.Status == "running" || row.Status == "queued" || row.Status == "paused" {
			active++
		}
		if !u.initialized || u.seen[identity] == state || row.Occupied || row.Waiting == "" && row.Status != "completed" && row.Status != "failed" {
			continue
		}
		if u.seen[identity] == "" && row.Updated.Before(u.start) {
			continue
		}
		win := w.desktop.window
		if win != nil && win.IsFocused() && k == noticeKey(w.target.dir, w.selected.Peek()) {
			continue
		}
		unread[k] = true
		if win == nil || w.desktop.prefs.Peek().MuteNotifications || !mygo.NotificationsSupported() {
			continue
		}
		if n := u.alerts[k]; n != nil {
			n.Close()
		}
		// Never put session titles, prompts, tool arguments or paths on the lock screen.
		n := mygo.NewNotification(mygo.NotificationOptions{Title: "Lune", Body: tr("Task center") + " · " + taskLabel(row)})
		n.OnClick(func() {
			w.post(w.life, func() {
				if win.IsMinimized() {
					win.Restore()
				}
				win.Show()
				win.Focus()
				action := ""
				if row.Waiting != "" {
					action = "respond"
				}
				w.visitTask(row, action)
			})
		})
		u.alerts[k] = n
		go func() { _ = n.ShowContext(w.life) }()
	}
	u.rows.Set(tasks)
	u.initialized = true
	u.seen = seen
	u.count.Set(active)
	u.live.Set(live)
	u.unreadSessions.Set(unread)
}
