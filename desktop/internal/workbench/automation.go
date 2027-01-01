package workbench

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/automation"
	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

var clockIcon = shape("M21 12a9 9 0 1 1-18 0 9 9 0 1 1 18 0M12 7v5l4 2")

const dateLayout = "2006-01-02 15:04"

func (w *Window) startClock() {
	if w.private == nil || w.bundle.Core == nil || w.scheduleWake != nil {
		return
	}
	w.scheduleWake = make(chan struct{}, 1)
	store := automation.Store{Private: w.private}
	w.jobWorkers.Add(1)
	go func() {
		defer w.jobWorkers.Done()
		store.RunClock(w.life, w.profile, w.bundle.Core, w.version, w.updates.start, w.scheduleWake, func(run automation.Run, err error) {
			w.post(w.life, func() {
				if err != nil {
					w.notice.Set(tr(err.Error()))
				}
				if run.Session != "" {
					w.loadSpaces(false)
				}
				w.updateTasks(false)
			})
		})
	}()
}
func (w *Window) schedulesChanged() {
	select {
	case w.scheduleWake <- struct{}{}:
	default:
	}
	w.automations()
}
func (w *Window) dispatchAutomation(rule automation.Rule) {
	if w.private == nil || w.life.Err() != nil {
		return
	}
	store := automation.Store{Private: w.private}
	started := w.updates.start
	w.jobWorkers.Add(1)
	go func() {
		defer w.jobWorkers.Done()
		ctx, cancel := context.WithTimeout(w.life, 45*time.Second)
		defer cancel()
		run, err := store.Dispatch(ctx, w.bundle.Core, w.version, &rule, started, time.Now())
		if run.ID == "" && err == nil {
			return
		}
		w.post(w.life, func() {
			if err != nil {
				w.notice.Set(tr(err.Error()))
			}
			if run.Session != "" {
				w.loadSpaces(false)
			}
			w.automations()
			w.updateTasks(false)
		})
	}()
}
func (w *Window) automations() {
	if w.private == nil {
		w.notice.Set(tr("Secure storage unavailable · drafts and automations disabled"))
		return
	}
	store := automation.Store{Private: w.private}
	catalog, _, err := store.Load()
	if err != nil {
		w.recoveryError(err)
		return
	}
	w.show(tr("Automations"), 810, func() {
		ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
			ui.Text(tr("Local time · runs only while Lune is open. Missed runs are skipped.")).Style(muted, s.Grow(1))
			iconButton(tr("Refresh"), refreshIcon, w.automations)
			ui.PrimaryButton(tr("New schedule")).Disabled(func() bool { return w.peer.Workspace() == nil }).OnClick(w.newSchedule)
		})
		if len(catalog.Rules) == 0 && w.peer.Workspace() == nil {
			ui.Text(tr("Open a local workspace to schedule a task.")).Style(muted, s.Padding(12))
		}
		ui.ScrollView().Style(s.MaxHeight(245)).Children(func() {
			for _, r := range catalog.Rules {
				ui.Column().Style(s.Gap(6), s.Padding(12), s.Margin(3, 0), s.Background(subtle), s.Radius(12)).Children(func() {
					ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
						ui.Text(r.Name).Style(strong, ellipsis, s.Grow(1)).Tooltip(r.Workspace)
						badge := "Paused"
						if r.Enabled {
							badge = r.Deadline().Format(dateLayout)
						}
						ui.Text(tr(badge)).Style(muted)
						toggle := "Enable"
						if r.Enabled {
							toggle = "Pause"
						}
						ui.Button(tr(toggle)).Style(flat).OnClick(func() {
							if err := store.SetEnabled(r, !r.Enabled, time.Now()); err != nil {
								w.task.errorText.Set(tr(err.Error()))
								return
							}
							w.schedulesChanged()
						})
						menuIcon(tr("Schedule actions"), moreIcon, func(m *ui.Menu) {
							m.Item(tr("Edit schedule")).OnClick(func() { w.editSchedule(r, false) })
							m.Item(tr("Duplicate schedule")).OnClick(func() { w.editSchedule(r, true) })
						})
						ui.Button(tr("Run now")).OnClick(func() {
							w.confirm(tr("Run now"), r.Name+"\n"+r.Workspace+"\n"+tr(r.Permission)+" · "+r.Model+"\n"+r.Prompt, tr("Run now"), func() { w.dispatchAutomation(r) })
						})
						iconButton(tr("Delete"), closeIcon, func() {
							w.confirm(tr("Delete schedule"), r.Name+"\n"+tr("Existing sessions are kept."), tr("Delete"), func() {
								if err := store.Remove(r); err != nil {
									w.recoveryError(err)
									return
								}
								w.schedulesChanged()
							})
						})
					})
					rule := tr(r.Frequency)
					if r.Frequency == "interval" {
						rule = fmt.Sprintf(tr("Every %d minutes"), r.Minutes)
					}
					ui.Text(fmt.Sprintf("%s · %s · %s · %s · %d tokens", filepath.Base(r.Workspace), rule, r.Model, tr(r.Permission), r.Budget)).Style(muted, ellipsis)
					ui.Text(r.Prompt).Selectable().Style(s.FontSize(13), s.MaxLines(2), ellipsis).TooltipTruncated()
				})
			}
		})
		ui.Text(tr("Run history")).Style(strong)
		ui.ScrollView().Style(s.MaxHeight(190)).Children(func() {
			for _, r := range catalog.Runs {
				ui.Row().Style(s.Align(s.Center), s.Height(34), s.Gap(10)).Children(func() {
					ui.Text(r.Started.Local().Format(dateLayout)).Style(muted)
					ui.Text(r.Name).Style(ellipsis, s.Grow(1))
					ui.Text(tr(r.Status)).Style(muted)
					if r.Reason != "" {
						ui.Text(tr(r.Reason)).Style(muted, ellipsis, s.TextColor(danger), s.MaxWidth(225)).Tooltip(tr(r.Reason))
					}
					if r.Session != "" {
						ui.Button(tr("Open")).Style(flat).OnClick(func() {
							w.visitTask(local.Task{Workspace: r.Workspace, SessionID: r.Session, ExecutionID: r.Execution}, "")
						})
					}
				})
			}
		})
	})
}
func (w *Window) newSchedule() { w.editSchedule(automation.Rule{}, false) }
func (w *Window) editSchedule(previous automation.Rule, duplicate bool) {
	dir := w.target.dir
	if previous.ID != "" {
		dir = previous.Workspace
	}
	if dir == "" || w.peer.Workspace() == nil || w.target.dir != dir {
		w.task.errorText.Set(tr("Open the schedule's workspace first"))
		return
	}
	models := []string{}
	for _, m := range w.selection.models.Peek() {
		if m.Profile != "" && !slices.Contains(models, m.Profile) {
			models = append(models, m.Profile)
		}
	}
	if len(models) == 0 {
		w.task.errorText.Set(tr("No models available"))
		w.loadModels()
		return
	}
	model := ui.NewSignal(models[0])
	if m := w.settings().ModelProfile; slices.Contains(models, m) {
		model.Set(m)
	}
	title, prompt := ui.NewSignal(""), ui.NewSignal("")
	at := ui.NewSignal(time.Now().Add(5 * time.Minute).Format(dateLayout))
	interval, budget := ui.NewSignal("60"), ui.NewSignal("100000")
	mode, freq := ui.NewSignal("read-only"), ui.NewSignal("once")
	heading, save := "New schedule", "Save & enable"
	if previous.ID != "" {
		title.Set(previous.Name)
		prompt.Set(previous.Prompt)
		mode.Set(previous.Permission)
		freq.Set(previous.Frequency)
		if previous.Deadline().After(time.Now()) {
			at.Set(previous.Deadline().Format(dateLayout))
		}
		interval.Set(strconv.Itoa(previous.Minutes))
		budget.Set(strconv.FormatInt(previous.Budget, 10))
		if !slices.Contains(models, previous.Model) {
			models = append(models, previous.Model)
		}
		model.Set(previous.Model)
		if duplicate {
			heading = "Duplicate schedule"
			title.Set(previous.Name + " · " + tr("Copy"))
			mode.Set("read-only")
		} else {
			heading = "Edit schedule"
			save = "Save"
		}
	}
	w.show(tr(heading), 660, func() {
		ui.Text(dir).Style(muted, ellipsis).Tooltip(dir)
		ui.TextInput(title).Label(tr("Schedule name")).Placeholder(tr("Schedule name")).Focus()
		ui.TextArea(prompt).Lines(3, 6).Placeholder(tr("Task prompt")).Label(tr("Task prompt"))
		optionRow(tr("Frequency"), func() {
			ui.Button(func() string { return tr(freq.Get()) }).Menu(func(m *ui.Menu) {
				for _, f := range []string{"once", "interval", "daily", "weekly"} {
					m.Item(tr(f)).Checked(freq.Peek() == f).OnClick(func() { freq.Set(f) })
				}
			})
		})
		optionRow(tr("First run · local time"), func() { ui.TextInput(at).Label(tr("First run")).Placeholder("YYYY-MM-DD HH:MM").Style(s.Width(204)) })
		ui.Show(func() bool { return freq.Get() == "interval" }, func() { optionRow(tr("Minutes"), func() { ui.TextInput(interval).Style(s.Width(170)) }) })
		optionRow(tr("Model"), func() { ui.Select(model, models).Style(s.Width(204)) })
		optionRow(tr("Permissions"), func() {
			ui.Button(func() string { return tr(mode.Get()) }).Menu(func(m *ui.Menu) {
				for _, kind := range []string{"read-only", "workspace"} {
					m.Item(tr(kind)).Checked(mode.Peek() == kind).OnClick(func() { mode.Set(kind) })
				}
			})
		})
		optionRow(tr("Token budget"), func() { ui.TextInput(budget).Label(tr("Token budget")).Style(s.Width(170)) })
		ui.Text(tr("Each run creates a separate session. Approvals require your response.")).Style(muted)
		ui.Row().Style(s.Align(s.Center), s.Gap(6), s.Justify(s.End)).Children(func() {
			ui.Button(tr("Cancel")).OnClick(w.automations)
			ui.PrimaryButton(tr(save)).OnClick(func() {
				first, err := time.ParseInLocation(dateLayout, strings.TrimSpace(at.Peek()), time.Local)
				if err != nil || first.Format(dateLayout) != strings.TrimSpace(at.Peek()) || !first.After(time.Now()) {
					w.task.errorText.Set(tr("Enter a future date as YYYY-MM-DD HH:MM"))
					return
				}
				n, _ := strconv.Atoi(interval.Peek())
				limit, e := strconv.ParseInt(budget.Peek(), 10, 64)
				if e != nil || limit <= 0 {
					w.task.errorText.Set(tr("Invalid token budget"))
					return
				}
				identity, err := workspace.FilesystemIdentity(dir)
				if err != nil {
					w.task.errorText.Set(err.Error())
					return
				}
				r := automation.Rule{ID: client.ID(), Name: strings.TrimSpace(title.Peek()), Workspace: dir, Identity: identity, Model: model.Peek(), Permission: mode.Peek(), Budget: limit, Prompt: prompt.Peek(), Frequency: freq.Peek(), Next: first, Minutes: n, Enabled: true}
				store := automation.Store{Private: w.private}
				if previous.ID != "" && !duplicate {
					r.ID = previous.ID
					r.Enabled = previous.Enabled
					err = store.Replace(previous, r)
				} else {
					err = store.Add(r)
				}
				if err != nil {
					w.task.errorText.Set(tr(err.Error()))
					return
				}
				w.schedulesChanged()
			})
		})
	})
}
