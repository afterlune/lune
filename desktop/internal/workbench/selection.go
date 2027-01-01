package workbench

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

var efforts = []string{"default", "none", "minimal", "low", "medium", "high", "xhigh", "max"}
var recoveries = []string{"default", "safe", "auto", "persistent", "off"}

type selection struct {
	previewSeq  uint64
	defaults    *ui.Signal[*client.Session]
	models      *ui.Signal[[]client.Model]
	permissions *ui.Signal[client.Permission]
	draft       *ui.Signal[client.Params]
}

func newSelection() selection {
	return selection{
		defaults: ui.NewSignal[*client.Session](nil), models: ui.NewSignalFunc[[]client.Model](nil, nil),
		permissions: ui.NewSignalFunc(client.Permission{}, nil), draft: ui.NewSignalFunc[client.Params](nil, nil),
	}
}
func (w *Window) loadModels() {
	request(w, w.link, func(ctx context.Context, c *client.Client) ([]client.Model, error) {
		var options []client.Model
		err := c.Call(ctx, "model.list", nil, &options)
		return options, err
	}, func(items []client.Model) { w.selection.models.Set(items) })
	request(w, w.link, func(ctx context.Context, c *client.Client) (client.Permission, error) {
		var p client.Permission
		err := c.Call(ctx, "permission.get", nil, &p)
		return p, err
	}, func(p client.Permission) { w.selection.permissions.Set(p) })
}

func (w *Window) previewSettings(p client.Params, editing bool) {
	c, ctx := w.peer, w.session
	if c == nil || ctx == nil || w.selected.Peek() != "" {
		return
	}
	if !slices.Contains(c.Hello.Capabilities, "session.defaults") {
		w.selection.draft.Set(p)
		return
	}
	// Loading a draft is an observation. Only a user-requested change
	// blocks admission until the service has validated the new settings.
	w.selection.previewSeq++
	seq := w.selection.previewSeq
	if editing {
		w.task.busy.Set(true)
	}
	go func() {
		var result client.Session
		err := c.Call(ctx, "session.defaults", client.Params{"settings": p}, &result)
		w.post(ctx, func() {
			if seq != w.selection.previewSeq {
				return
			}
			if editing {
				w.task.busy.Set(false)
			}
			if err != nil {
				w.notice.Set(err.Error())
				return
			}
			w.selection.draft.Set(p)
			w.selection.defaults.Set(&result)
			if result.Notice != "" {
				w.notice.Set(result.Notice)
			}
		})
	}()
}

func (w *Window) settings() client.SessionSettings {
	if v := w.view.Get(); v != nil {
		return v.Session.Settings
	}
	if defaults := w.selection.defaults.Get(); defaults != nil {
		return defaults.Settings
	}
	p := w.selection.draft.Get()
	var out client.SessionSettings
	if p != nil {
		data, _ := json.Marshal(p)
		_ = json.Unmarshal(data, &out)
	}
	return out
}

func (w *Window) modelProfile() string {
	var roles *client.Roles
	if v := w.view.Get(); v != nil {
		if task := v.State.Task; task.ModelProfile != "" {
			return task.ModelProfile
		}
		roles = v.Session.Roles
	} else if preview := w.selection.defaults.Get(); preview != nil {
		roles = preview.Roles
	}
	if roles != nil {
		if w.task.plan.Get() {
			return roles.Planning.Profile
		}
		return roles.Execution.Profile
	}
	return w.settings().ModelProfile
}

func (w *Window) modelLabel() string {
	if v := w.view.Get(); v != nil && v.State.Task.Model != "" {
		return v.State.Task.Model
	}
	if name := w.modelProfile(); name != "" {
		return name
	}
	return tr("Default model")
}

func (w *Window) showModelSource() {
	if w.peer.Local() == nil || w.bundle.Core == nil || w.session == nil {
		return
	}
	dir, profile := w.target.dir, w.modelProfile()
	w.show(tr("Model source"), 555, func() {
		ctx, cancel := context.WithCancel(w.session)
		ui.OnCleanup(cancel)
		info := ui.NewSignalFunc[map[string]string](nil, nil)
		ui.Text(dir).Style(muted, ellipsis).Tooltip(dir)
		ui.Dynamic(func() {
			row := info.Get()
			if row == nil {
				ui.Text(tr("Loading…")).Style(muted)
				return
			}
			if len(row) == 0 {
				ui.Text(tr("Model unavailable · check settings and sign-in")).Style(s.TextColor(danger))
				return
			}
			for _, pair := range [][2]string{{"Profile", "profile"}, {"Profile source", "profileSource"}, {"Model", "model"}, {"Provider", "provider"}, {"Provider source", "providerSource"}, {"Protocol", "protocol"}, {"Service origin", "origin"}, {"Credential source", "credentialSource"}} {
				label, value := pair[0], row[pair[1]]
				if value == "" {
					value = tr("Not recorded")
				} else if strings.HasSuffix(pair[1], "Source") {
					value = tr(value)
				}
				ui.Row().Style(s.Align(s.Center), s.Gap(14)).Children(func() {
					ui.Text(tr(label)).Style(muted, s.Width(145))
					ui.Text(value).Selectable().Style(strong, ellipsis, s.Grow(1)).TooltipTruncated()
				})
			}
			ui.Text(tr("Saved configuration · inspecting the source makes no model request.")).Style(muted)
		})
		ui.Row().Style(s.Justify(s.End)).Children(func() { ui.Button(tr("Choose model")).OnClick(w.chooseModel) })
		go func() {
			var result map[string]string
			err := w.bundle.Core.Request(ctx, "model/source", client.Params{"scope": dir, "name": profile}, &result)
			w.post(ctx, func() {
				if err != nil {
					result = map[string]string{}
				}
				info.Set(result)
			})
		}()
	})
}

func (w *Window) chooseModel() {
	query := ui.NewSignal("")
	w.show(tr("Choose model"), 540, func() {
		ui.SearchField(query).Placeholder(tr("Search models and providers")).Label(tr("Search models")).Focus()
		found := ui.NewMemoFunc(func() []client.Model {
			q := strings.ToLower(strings.TrimSpace(query.Get()))
			var matches []client.Model
			for _, m := range w.selection.models.Get() {
				if strings.Contains(strings.ToLower(strings.Join([]string{m.Model, m.Profile, m.Provider, m.DisplayName}, " ")), q) {
					matches = append(matches, m)
				}
			}
			slices.SortStableFunc(matches, func(a, b client.Model) int { return strings.Compare(a.Provider, b.Provider) })
			return matches
		}, slices.Equal)
		ui.List(found, func(m client.Model) string { return m.Profile }, func(m client.Model, row ui.ListRow) {
			ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
				i := row.Index()
				if i == 0 || found.Get()[i-1].Provider != m.Provider {
					ui.Text(m.Provider).Style(muted, strong, s.Padding(10, 8, 3, 8))
				}
				label := m.DisplayName
				if label == "" {
					label = m.Profile
				}
				ui.Button("").Label(m.Profile).Style(flat, s.MinWidth(0), s.Grow(1), s.Justify(s.Start), s.When(func() bool { return w.settings().ModelProfile == m.Profile }, s.Background(tint))).
					OnClick(func() { w.setOption("modelProfile", m.Profile) }).Children(func() {
					ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(3)).Children(func() {
						ui.Text(label).Style(strong, ellipsis)
						ui.Text(m.Provider+"  ·  "+m.Model).Style(muted, ellipsis)
					})
					if m.SupportsInputImages {
						ui.Text(tr("Images")).Style(muted)
					}
					if m.SupportsInputAudio {
						ui.Text(tr("Audio")).Style(muted)
					}
					if m.SupportsInputVideo {
						ui.Text(tr("Video")).Style(muted)
					}
					if m.ContextWindow > 0 {
						ui.Text(tokens(m.ContextWindow)).Style(muted)
					}
				})
			})
		}).RowStyle(s.Padding(2)).Style(s.Height(290))
		ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Button(tr("Default model")).OnClick(func() { w.setOption("modelProfile", "") })
			if w.peer.Local() != nil {
				ui.Button(tr("Model source")).OnClick(w.showModelSource)
			}
			ui.Spacer()
			ui.Button(tr("Refresh")).OnClick(w.loadModels)
		})
	})
}

func settingsRequest(id string, changes client.Params, local bool) client.Params {
	_, model := changes["modelProfile"]
	_, effort := changes["reasoningEffort"]
	return client.Params{"sessionId": id, "settings": changes, "rememberModel": model && local, "rememberEffort": effort && local}
}

func (w *Window) setOption(field string, value any) {
	if field == "recovery" && value == "persistent" {
		w.confirm(tr("Persistent recovery"), tr("Repeated timeouts may cause additional charges. Apply to future tasks?"), tr("Enable"), func() { w.setOptions(client.Params{field: value}) })
		return
	}
	w.setOptions(client.Params{field: value})
}

func (w *Window) setOptions(changes client.Params) {
	if w.blocked() || w.peer == nil {
		return
	}
	w.dismiss()
	id := w.selected.Peek()
	if id == "" {
		p := client.Params{}
		maps.Copy(p, w.selection.draft.Peek())
		maps.Copy(p, changes)
		w.previewSettings(p, true)
		return
	}
	local := !w.remote.Peek()
	w.task.busy.Set(true)
	ctx, c := w.session, w.peer
	go func() {
		var reply struct{ Notice string }
		err := c.Call(ctx, "session.setSettings", settingsRequest(id, changes, local), &reply)
		w.post(ctx, func() {
			w.task.busy.Set(false)
			if err != nil {
				w.notice.Set(err.Error())
				return
			}
			if reply.Notice != "" {
				w.notice.Set(reply.Notice)
			}
			w.subscription.Refresh()
			w.list(false)
		})
	}()
}
func (w *Window) sessionOptions(m *ui.Menu) {
	m.Item(tr("Model…")).Disabled(w.blocked()).OnClick(w.chooseModel)
	m.Submenu(tr("Reasoning effort"), w.effortMenu)
	m.Submenu(tr("Permissions"), w.permissionMenu)
	m.Submenu(tr("Recovery"), w.recoveryMenu)
	m.Item(tr("Context limits…")).Disabled(w.blocked()).OnClick(w.limits)
	m.Item(tr("Usage and status…")).OnClick(w.usage)
}

func (w *Window) effortMenu(m *ui.Menu) {
	settings := w.settings()
	for _, level := range efforts {
		value := level
		if level == "default" {
			value = ""
		}
		m.Item(tr(level)).Checked(settings.ReasoningEffort == value).Disabled(w.blocked()).OnClick(func() { w.setOption("reasoningEffort", value) })
	}
}
func (w *Window) permissionMenu(m *ui.Menu) {
	v := w.view.Peek()
	p := w.selection.permissions.Peek()
	mode := w.settings().PermissionMode
	if mode == "" {
		mode = p.Mode
	}
	for _, choice := range p.Modes {
		m.Item(tr(choice)).Checked(choice == mode).Disabled(w.blocked() || v != nil && v.Session.Analysis != nil).OnClick(func() { w.setOption("permissionMode", choice) })
	}
	if w.target.dir != "" {
		m.Submenu(tr("Workspace default"), func(sub *ui.Menu) {
			for _, choice := range p.Modes {
				sub.Item(tr(choice)).Checked(choice == p.Mode).OnClick(func() { w.workspacePermission(choice) })
			}
		})
	}
}
func (w *Window) workspacePermission(mode string) {
	dir, ctx := w.target.dir, w.link
	if dir == "" || !slices.Contains(w.selection.permissions.Peek().Modes, mode) {
		return
	}
	w.confirm(tr("Workspace permissions"), tr("Use ")+mode+tr(" for new sessions in this workspace?"), tr("Save"), func() {
		go func() {
			err := w.bundle.Core.Request(ctx, "workspaces/permission", client.Params{"path": dir, "permissionMode": mode}, nil)
			w.post(ctx, func() {
				if err != nil {
					w.notice.Set(err.Error())
					return
				}
				w.loadModels()
			})
		}()
	})
}

func (w *Window) recoveryMenu(m *ui.Menu) {
	current := w.settings().Recovery
	for _, mode := range recoveries {
		value := mode
		if value == "default" {
			value = ""
		}
		m.Item(tr(mode)).Checked(value == current).Disabled(w.blocked()).OnClick(func() { w.setOption("recovery", value) })
	}
}

func number(n *int64) string {
	if n == nil {
		return ""
	}
	return strconv.FormatInt(*n, 10)
}
func (w *Window) limits() {
	orig := w.settings()
	contextWindow, output, reserve := ui.NewSignal(number(orig.ContextWindow)), ui.NewSignal(number(orig.MaxOutputTokens)), ui.NewSignal(number(orig.ReserveOutputTokens))
	auto := "default"
	if orig.AutoCompact != nil {
		auto = strconv.FormatBool(*orig.AutoCompact)
	}
	enabled := ui.NewSignal(auto)
	threshold := ui.NewSignal("")
	if orig.AutoCompactThreshold != nil {
		threshold.Set(strconv.FormatFloat(*orig.AutoCompactThreshold, 'g', -1, 64))
	}
	w.show(tr("Session limits"), 520, func() {
		ui.Text(tr("Blank values follow the active model. Changes apply to future turns.")).Style(muted)
		for _, field := range []struct {
			label string
			value *ui.Signal[string]
		}{{tr("Context window"), contextWindow}, {tr("Maximum output"), output}, {tr("Output reserve"), reserve}, {tr("Compaction threshold"), threshold}} {
			optionRow(field.label, func() { ui.TextInput(field.value).Placeholder(tr("Auto")).Label(field.label).Style(s.Width(155)) })
		}
		optionRow(tr("Automatic compaction"), func() { ui.Select(enabled, []string{"default", "true", "false"}) })
		ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
			ui.Button(tr("Cancel")).OnClick(w.dismiss)
			ui.PrimaryButton(tr("Save")).OnClick(func() {
				p := client.Params{}
				for key, value := range map[string]string{"contextWindow": contextWindow.Peek(), "maxOutputTokens": output.Peek(), "reserveOutputTokens": reserve.Peek()} {
					if value == "" {
						p[key] = nil
						continue
					}
					n, err := strconv.ParseInt(value, 10, 64)
					if err != nil || n < 0 {
						w.task.errorText.Set(tr("Use a nonnegative token count."))
						return
					}
					p[key] = n
				}
				p["autoCompact"] = nil
				if enabled.Peek() != "default" {
					p["autoCompact"] = enabled.Peek() == "true"
				}
				p["autoCompactThreshold"] = nil
				if threshold.Peek() != "" {
					n, err := strconv.ParseFloat(threshold.Peek(), 64)
					if err != nil || !(n > 0 && n <= 1) {
						w.task.errorText.Set(tr("Threshold must be between zero and one."))
						return
					}
					p["autoCompactThreshold"] = n
				}
				w.setOptions(p)
			})
		})
	})
}

func tokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	default:
		return fmt.Sprint(n)
	}
}

func (w *Window) usage() {
	w.show(tr("Usage and status"), 650, w.usageDetails)
}
func (w *Window) usageDetails() {
	ui.ScrollView().Style(s.MaxHeight(420)).Children(func() {
		ui.Dynamic(func() {
			v := w.view.Get()
			if v == nil {
				ui.Text(tr("No session selected"))
				return
			}
			t, session := v.State.Task, v.Session
			gap := float32(10)
			if w.desktop.prefs.Get().CompactUsage {
				gap = 4
			}
			ui.Column().Style(s.Gap(gap), s.Padding(8)).Children(func() {
				ui.Text(sessionTitle(session)).Style(strong)
				ui.Text(fmt.Sprintf("%s  ·  %s  ·  %s", t.Status, session.Settings.ModelProfile, session.Settings.PermissionMode)).Selectable()
				if t.ExecutionID != "" {
					ui.Text(t.ExecutionID).Selectable().Style(muted)
					ui.Text(fmt.Sprintf(tr("Running · %s / %s · %s · context %d · output %d"), t.Provider, t.Model, t.ReasoningEffort, t.ContextWindow, t.MaxOutputTokens))
				}
				policy := t.Execution.Recovery
				if policy == "" {
					policy = session.Settings.Recovery
				}
				if policy == "" {
					policy = session.RecoveryDefault
				}
				ui.Text(tr("Recovery · ") + policy)
				if r := session.Roles; r != nil {
					for _, entry := range []struct {
						name string
						role client.Role
					}{{tr("Planning"), r.Planning}, {tr("Execution"), r.Execution}, {tr("Subagent"), r.Subagent}} {
						ui.Text(fmt.Sprintf("%s · %s / %s · %s / %s", entry.name, entry.role.Profile, entry.role.Effort, tokens(entry.role.Context), tokens(entry.role.Output))).Style(muted)
					}
				}
				ui.Divider()
				if r := session.LastRequest(); r != nil {
					ui.Text(fmt.Sprintf(tr("Last request · %s / %s · %s · context %d · output %d"), r.Provider, r.Model, r.Effort, r.Context, r.MaxOutput))
				}
				ui.Textf(tr("Committed context estimate · %d"), session.ContextEstimate)
				usageLine(tr("Task"), session.TaskUsage)
				usageLine(tr("Session"), session.SessionUsage)
				for _, id := range slices.Sorted(maps.Keys(session.AgentUsage)) {
					usageLine(id, session.AgentUsage[id])
				}
				ui.Divider()
				if w.peer != nil {
					w.fold(tr("Core capabilities"), func() {
						if w.peer != nil {
							ui.Text(strings.Join(w.peer.Hello.Capabilities, "  ·  ")).Selectable().Style(muted)
						}
					})
				}
				ui.Text(tr("Recent requests")).Style(strong)
				for _, r := range slices.Backward(session.UsageRequests) {
					ui.Text(fmt.Sprintf(tr("%s · %s / %s · %s · %d in · %d cached · %d out"), r.Purpose, r.Provider, r.Model, r.Effort, r.Usage.Input, r.Usage.InputDetails.Cached, r.Usage.Output)).Selectable().Style(muted)
				}
			})
		})
	})
}
func usageLine(label string, u client.Usage) {
	ui.Textf(tr("%s  ·  %d requests  ·  %d in  ·  %d out  ·  %d reasoning"), label, u.Requests, u.Input, u.Output, u.Reasoning)
	cache := fmt.Sprintf(tr("%d cached"), u.Cached)
	if u.CacheInput > 0 {
		cache += fmt.Sprintf(" (%.1f%%)", float64(u.Cached)*100/float64(u.CacheInput))
	}
	if u.Speed != nil && u.Speed.GenerationTPS > 0 {
		cache += fmt.Sprintf(tr("  ·  %.1f tok/s  ·  %.0f ms TTFT"), u.Speed.GenerationTPS, u.Speed.AverageTTFTMs)
	}
	if u.Unconfirmed > 0 {
		cache += fmt.Sprintf(tr("  ·  %d unconfirmed"), u.Unconfirmed)
	}
	ui.Text(cache).Style(muted)
}

func (w *Window) currentEffort() string {
	cfg := w.settings()
	effort := cfg.ReasoningEffort
	if v := w.view.Get(); v != nil && v.State.Task.Model != "" {
		effort = v.State.Task.ReasoningEffort
	}
	return effort
}
func (w *Window) effortLabel() string { return displayOption(w.currentEffort()) }
func displayOption(value string) string {
	label := tr(value)
	if label != "" && label == value && label[0] >= 'a' && label[0] <= 'z' {
		return strings.ToUpper(label[:1]) + label[1:]
	}
	return label
}
func (w *Window) selectionLabel() string {
	effort := w.currentEffort()
	label := w.modelLabel()
	if effort != "" {
		label += " · " + effort
	}
	return label
}
func (w *Window) permissionLabel() string {
	mode := w.settings().PermissionMode
	if mode == "" {
		mode = w.selection.permissions.Get().Mode
	}
	if mode == "" {
		return tr("Permissions")
	}
	return displayOption(mode)
}
