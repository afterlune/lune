package workbench

import (
	"context"
	"maps"
	"strings"
	"time"

	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/automation"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

type taskUpdates struct {
	start                      time.Time
	active, again, initialized bool
	seen                       map[string]string
	unreadSessions             *ui.Signal[map[string]bool]
	live                       *ui.Signal[map[string]local.Task]
	count                      *ui.Signal[int]
	alerts                     map[string]*mygo.Notification
}

func newTaskUpdates() taskUpdates {
	return taskUpdates{unreadSessions: ui.NewSignalFunc(map[string]bool{}, maps.Equal), live: ui.NewSignalFunc(map[string]local.Task{}, maps.Equal), count: ui.NewSignal(0), alerts: map[string]*mygo.Notification{}}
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
		w.recoveryTick()
		w.updateTasks(true)
	})
}
func (w *Window) updateTasks(periodic bool) {
	if w.bundle.Core == nil || w.life.Err() != nil {
		return
	}
	if periodic {
		w.ui.After(8*time.Second, func() { w.updateTasks(true) })
	}
	if w.updates.active {
		w.updates.again = true
		return
	}
	w.updates.active = true
	ctx, cancel := context.WithTimeout(w.life, 6*time.Second)
	w.jobWorkers.Add(1)
	go func() {
		defer w.jobWorkers.Done()
		defer cancel()
		tasks, err := w.bundle.Core.Tasks(ctx)
		if err == nil && w.private != nil {
			err = (automation.Store{Private: w.private}).Reconcile(ctx, tasks, time.Now())
		}
		w.post(w.life, func() {
			w.updates.active = false
			if err == nil {
				w.observeTasks(tasks)
			}
			if periodic && w.private != nil {
				w.dispatchAutomation("")
			}
			if w.updates.again {
				w.updates.again = false
				w.updateTasks(false)
			}
		})
	}()
}
func (w *Window) observeTasks(tasks []local.Task) {
	u := &w.updates
	live := map[string]local.Task{}
	seen := map[string]string{}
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
	u.initialized = true
	u.seen = seen
	u.count.Set(active)
	u.live.Set(live)
	u.unreadSessions.Set(unread)
}
