package workbench

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Only an unsaved editor draft lives here. The service resolves scope,
// validates the whole project, protects credentials and commits atomically.
type configEditor struct {
	baseline                     []byte
	conflict                     bool
	w                            *Window
	scope, importID              string
	view                         client.Config
	doc                          client.Params
	providers, profiles, servers client.Params
	saving                       bool
}

func object(parent client.Params, key string) client.Params {
	if v, ok := parent[key].(client.Params); ok {
		return v
	}
	return client.Params{}
}
func section(parent client.Params, key string) client.Params {
	v := object(parent, key)
	parent[key] = v
	return v
}
func value(m client.Params, key string) string {
	v, _ := m[key].(string)
	return v
}
func fieldText(m client.Params, key string) string {
	if m[key] == nil {
		return ""
	}
	return fmt.Sprint(m[key])
}
func unsetBlank(m client.Params, k, v string) {
	if v == "" {
		delete(m, k)
	} else {
		m[k] = v
	}
}

func editorFor(w *Window, scope string, v client.Config) *configEditor {
	if v.Document == nil {
		v.Document = client.Params{}
	}
	models := section(v.Document, "models")
	servers := client.Params{}
	for name, summary := range v.MCPServers {
		item := maps.Clone(summary)
		if keys, ok := item["envKeys"]; ok {
			item["keepEnvKeys"] = keys
			delete(item, "envKeys")
		}
		servers[name] = item
	}
	d := &configEditor{w: w, scope: scope, doc: v.Document, view: v, providers: section(models, "providers"), profiles: section(models, "profiles"), servers: servers}
	d.baseline, _ = json.Marshal(d.doc)
	return d
}

func (d *configEditor) changed() bool {
	current, err := json.Marshal(d.doc)
	return d.importID != "" || err != nil || !bytes.Equal(current, d.baseline)
}

func (d *configEditor) confirmDiscard(previous *dialog, next func()) {
	w := d.w
	w.show(tr("Discard unsaved settings?"), 480, func() {
		ui.Text(tr("Changes in this settings draft have not been saved.")).Style(muted)
		ui.Row().Style(s.Gap(8), s.Justify(s.End)).Children(func() {
			ui.Button(tr("Keep editing")).OnClick(func() { w.dialog.Set(previous) }).AutoFocus()
			ui.Button(tr("Discard")).Style(flat, s.TextColor(danger)).OnClick(func() {
				w.dialog.Peek().resume = nil
				w.dismiss()
				if next != nil {
					next()
				}
			})
		})
	})
	w.dialog.Peek().resume = previous
}

func (w *Window) localSettings(scope string) {
	w.editSettings(scope, (*configEditor).open)
}

func (w *Window) editSettings(scope string, show func(*configEditor)) {
	if scope != "" && scope != w.target.dir {
		return
	}
	previous := w.dialog.Peek()
	go func() {
		var v client.Config
		err := w.bundle.Core.Request(w.life, "config/get", client.Params{"scope": scope}, &v)
		w.post(w.life, func() {
			if w.dialog.Peek() != previous {
				return
			}
			if err != nil {
				w.notice.Set(err.Error())
				return
			}
			show(editorFor(w, scope, v))
		})
	}()
}

func (d *configEditor) open() {
	w := d.w
	d.showSection("Models", func() {
		ui.Text(tr("Manage model providers and profiles for this scope.")).Style(muted)
		if len(d.providers) > 0 {
			ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
				ui.Text(tr("Providers")).Style(strong, s.Grow(1))
				ui.Button(tr("Add provider")).OnClick(func() { d.provider("") })
				ui.Button(tr("Add model")).OnClick(func() { d.model("", "", client.ProviderModel{}) })
			})
		}
		ui.ScrollView().Style(s.MinHeight(90), s.MaxHeight(330), s.Background(subtle), s.BorderWidth(.5), s.BorderColor(line), s.Radius(14)).Children(func() {
			ui.Column().Style(s.Gap(4), s.Padding(8)).Children(func() {
				if len(d.providers) == 0 {
					ui.Column().Style(s.Height(148), s.Gap(12), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
						ui.Icon(botIcon).Style(s.Width(24), s.Height(24), s.TextColor(secondary))
						ui.Text(tr("No providers configured in this scope yet.")).Style(muted)
						ui.Button("+  "+tr("Add provider")).Label(tr("Add provider")).Style(actionStyle, s.Height(32)).OnClick(func() { d.provider("") })
					})
				}
				for _, key := range slices.Sorted(maps.Keys(d.providers)) {
					provider := object(d.providers, key)
					ui.Row().Style(s.Align(s.Center), s.Gap(5)).Children(func() {
						ui.Text(key).Style(strong, ellipsis, s.Grow(1))
						ui.Text(value(provider, "protocol")).Style(muted)
						if slices.Contains(d.view.AvailableCredentials, key) {
							ui.Text(tr("Configured")).Style(muted)
						}
						ui.Button(tr("Models")).OnClick(func() { d.discover(key) })
						ui.Button(tr("Edit")).OnClick(func() { d.provider(key) })
					})
					for _, name := range slices.Sorted(maps.Keys(d.profiles)) {
						prof := object(d.profiles, name)
						if value(prof, "provider") != key {
							continue
						}
						ui.Row().Style(s.Align(s.Center), s.Gap(6), s.Padding(0, 0, 0, 12)).Children(func() {
							ui.Text(name+" · "+value(prof, "model")).Style(ellipsis, s.Grow(1))
							if value(object(d.doc, "models"), "defaultProfile") == name {
								ui.Text(tr("Default")).Style(s.TextColor(accent))
							} else {
								ui.Button(tr("Make default")).Style(flat).OnClick(func() { section(d.doc, "models")["defaultProfile"] = name; d.open() })
							}
							ui.Button(tr("Edit")).Style(flat).OnClick(func() { d.model(name, key, client.ProviderModel{}) })
						})
					}
				}
			})
		})
		options := slices.Sorted(maps.Keys(d.profiles))
		options = append(options, d.view.InheritedProfiles...)
		if len(options) > 0 {
			optionRow(tr("Default profile"), func() {
				models := section(d.doc, "models")
				current := ui.NewSignal(value(models, "defaultProfile"))
				ui.Select(current, options).OnChange(func() { models["defaultProfile"] = current.Peek() })
			})
		}
		ui.Row().Style(s.Gap(8), s.Align(s.Center)).Children(func() {
			ui.Button(tr("Advanced JSON editor")).Style(flat, s.Background(subtle), s.BorderWidth(.5), s.BorderColor(hairline), s.Grow(1), s.Justify(s.Start)).OnClick(d.advanced)
			if d.scope != "" {
				ui.Button(tr("Reset workspace…")).OnClick(func() {
					w.confirm(tr("Reset workspace settings"), tr("Remove the workspace overrides and use the shared defaults?"), tr("Reset"), func() { d.save(true) })
				})
			}
		})
		ui.Text(tr("Changes take effect when you save settings.")).Style(muted)
		ui.Row().Style(s.Gap(8), s.Justify(s.End)).Children(func() {
			ui.Button(tr("Cancel")).OnClick(w.dismiss)
			ui.PrimaryButton(tr("Save settings")).OnClick(func() { d.save(false) })
		})
	})
}

func (d *configEditor) save(reset bool) {
	if d.saving {
		return
	}
	w := d.w
	p := client.Params{"scope": d.scope, "revision": d.view.Revision}
	method := "config/save"
	if reset {
		method = "config/reset"
	} else {
		p["document"] = d.doc
		if d.importID != "" {
			p["importId"] = d.importID
		}
	}
	d.saving = true
	w.dismiss()
	w.notice.Set(tr("Saving settings…"))
	go func() {
		var saved client.Saved
		err := w.bundle.Core.Request(w.life, method, p, &saved)
		w.post(w.life, func() {
			d.saving = false
			if err != nil {
				w.notice.Set(err.Error())
				if w.dialog.Peek() == nil {
					d.conflict = errors.Is(err, local.ErrConfigConflict)
					d.open()
					if !d.conflict {
						w.task.errorText.Set(tr("Save failed · check model settings, credential origin and workspace overrides."))
					}
				}
				return
			}
			notice := tr("Settings saved")
			if saved.ReloadPending {
				notice = tr("Settings saved · active work keeps its configuration until reload")
			} else if saved.RequiresReconnect {
				notice = tr("Settings saved · reconnect to use the changes")
			}
			if len(saved.MCPWarnings) > 0 {
				notice += tr(" · check MCP server status")
			}
			if w.target.dir != "" && (d.scope == "" || d.scope == w.target.dir) {
				if w.peer == nil || saved.RequiresReconnect {
					w.attach()
				} else {
					w.loadModels()
					if w.subscription != nil {
						w.subscription.Refresh()
					}
				}
			}
			w.notice.Set(notice)
		})
	}()
}

func (d *configEditor) importConfig() {
	w := d.w
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Title: tr("Import Lune configuration"), Filters: []mygo.FileFilter{{Name: "JSON", Extensions: []string{"json"}}}})
	if err != nil {
		w.task.errorText.Set(err.Error())
		return
	}
	if len(paths) != 1 {
		return
	}
	dialog := w.dialog.Peek()
	go func() {
		res, err := client.Import(w.life, w.bundle.Core, paths[0])
		w.post(w.life, func() {
			if w.dialog.Peek() != dialog {
				return
			}
			if err != nil {
				w.task.errorText.Set(err.Error())
				return
			}
			summary := fmt.Sprintf(tr("%d provider credentials supplied · %d unresolved. Review the imported configuration before saving."), len(res.SuppliedKeys), len(res.UnresolvedKeys))
			w.confirm(tr("Replace settings draft"), summary, tr("Import"), func() {
				current := d.view
				current.Document = res.Document
				next := editorFor(w, d.scope, current)
				next.importID = res.ID
				next.open()
			})
		})
	}()
}

func parseLimit(text string) (int64, error) {
	t := strings.ToLower(strings.TrimSpace(text))
	if t == "" {
		return 0, nil
	}
	multiplier := int64(1)
	if strings.HasSuffix(t, "k") {
		multiplier = 1000
		t = strings.TrimSuffix(t, "k")
	} else if strings.HasSuffix(t, "m") {
		multiplier = 1_000_000
		t = strings.TrimSuffix(t, "m")
	}
	value, err := strconv.ParseInt(t, 10, 64)
	if err != nil || value < 0 || value > 9223372036854775807/multiplier {
		return 0, errors.New(tr("enter a nonnegative limit"))
	}
	return value * multiplier, nil
}

func (d *configEditor) runtime() {
	original := object(d.doc, "runtime")
	type field struct {
		key, label string
		v          *ui.Signal[string]
	}
	fields := []field{{"contextWindow", tr("Context window"), nil}, {"reserveOutputTokens", tr("Output reserve"), nil}, {"maxParallelAgents", tr("Parallel agents"), nil}, {"commandOutputMaxLines", tr("Command output lines"), nil}}
	for i := range fields {
		fields[i].v = ui.NewSignal(fieldText(original, fields[i].key))
	}
	threshold := ui.NewSignal(fieldText(original, "autoCompactThreshold"))
	enabled := ui.NewSignal(fieldText(original, "autoCompact"))
	if enabled.Peek() == "" {
		enabled.Set("default")
	}
	policy := ui.NewSignal(value(original, "recovery"))
	if policy.Peek() == "" {
		policy.Set("default")
	}
	d.showSection("Runtime & Agents", func() {
		ui.ScrollView().Style(s.MaxHeight(360)).Children(func() {
			ui.Column().Style(s.Gap(8), s.Padding(4)).Children(func() {
				for _, f := range fields {
					optionRow(f.label, func() { ui.TextInput(f.v).Label(f.label).Placeholder(tr("Auto")).Style(s.Width(165)) })
				}
				optionRow(tr("Automatic compaction"), func() { ui.Select(enabled, []string{"default", "true", "false"}) })
				optionRow(tr("Compaction threshold"), func() { ui.TextInput(threshold).Placeholder("0.85").Style(s.Width(165)) })
				optionRow(tr("Recovery"), func() { ui.Select(policy, recoveries) })
				ui.Show(func() bool { return policy.Get() == "persistent" }, func() { ui.Text(tr("Persistent retries may repeat billable requests.")).Style(muted) })
			})
		})
		d.backApply(func() {
			next := maps.Clone(original)
			for _, f := range fields {
				n, err := parseLimit(f.v.Peek())
				if err != nil {
					d.w.task.errorText.Set(err.Error())
					return
				}
				if f.v.Peek() == "" {
					delete(next, f.key)
				} else {
					next[f.key] = n
				}
			}
			if threshold.Peek() == "" {
				delete(next, "autoCompactThreshold")
			} else {
				n, err := strconv.ParseFloat(threshold.Peek(), 64)
				if err != nil || !(n > 0 && n <= 1) {
					d.w.task.errorText.Set(tr("Threshold must be between zero and one."))
					return
				}
				next["autoCompactThreshold"] = n
			}
			if enabled.Peek() == "default" {
				delete(next, "autoCompact")
			} else {
				next["autoCompact"] = enabled.Peek() == "true"
			}
			if policy.Peek() == "default" {
				delete(next, "recovery")
			} else {
				next["recovery"] = policy.Peek()
			}
			d.doc["runtime"] = next
			d.open()
		})
	})
}

func (d *configEditor) backApply(apply func()) {
	ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
		ui.Button(tr("Back")).OnClick(d.open)
		ui.PrimaryButton(tr("Apply to draft")).OnClick(apply)
	})
}

func (d *configEditor) showSection(section string, body func()) {
	d.w.task.errorText.Set("")
	d.w.dialog.Set(&dialog{title: section, settings: d, body: body})
}

func (d *configEditor) remoteSettings() {
	d.showSection("Remote & Token", func() {
		ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Text(tr("Remote services")).Style(strong, s.Grow(1))
			ui.Button(tr("Add remote…")).OnClick(func() { d.w.remoteForm(platform.Remote{}, false) })
		})
		ui.Text(tr("Remote services keep their own sessions and model settings. Local shells are unavailable.")).Style(muted)
		for _, r := range d.w.remotes {
			ui.Row().Style(s.Gap(6), s.Align(s.Center), s.Padding(12), s.Background(subtle), s.Radius(12)).Children(func() {
				ui.Text(r.Name+"  "+r.Address).Style(ellipsis, s.Grow(1)).Tooltip(r.Address)
				ui.Button(tr("Edit")).OnClick(func() { d.w.remoteForm(r, false) })
				ui.Button(tr("Connect")).OnClick(func() { d.w.remoteForm(r, true) })
			})
		}
		if len(d.w.remotes) > 0 {
			ui.Button(tr("Remote services")).Menu(d.w.remoteMenu).Style(s.AlignSelf(s.Start))
		}
	})
}

func (d *configEditor) generalSettings() {
	d.showSection("General", d.w.appearanceBody())
}

func (d *configEditor) settingsView(panel ui.Element, page *dialog) {
	w := d.w
	panel.Label(tr("Settings")).Material(frosted{surface}).Style(raised, s.Radius(28), s.Width(936), s.Height(704), s.MaxWidth(func() float32 { return max(0, w.size.Get().Width-32) }), s.MaxHeight(func() float32 { return max(0, w.size.Get().Height-36) }), s.Padding(0), s.Gap(0), s.Overflow(s.Clip))
	ui.Row().Style(s.Height(54), s.Align(s.Center), s.Padding(0, 16, 0, 24), s.BorderWidth(0, 0, .5, 0), s.BorderColor(hairline)).Children(func() {
		ui.Text(tr("Settings")).Style(s.FontWeight(s.Medium), s.FontSize(15.5))
		if d.scope != "" {
			ui.Text("  /  "+filepath.Base(d.scope)).Style(muted, ellipsis)
		}
		ui.Spacer()
		iconButton(tr("Close"), closeIcon, w.dismiss)
	})
	narrow := func() bool { return w.size.Get().Width < 690 }
	ui.Row().Style(fill, s.Align(s.Stretch), s.When(narrow, s.Direction(s.Vertical))).Children(func() {
		ui.Column().Style(s.Width(218), s.Gap(2), s.Background(subtle), s.BorderWidth(0, .5, 0, 0), s.BorderColor(hairline), s.Padding(12, 10), s.When(narrow, s.Direction(s.Horizontal), s.Width(s.Fill), s.Height(54), s.Overflow(s.ScrollX), s.Padding(10))).Children(func() {
			for _, tab := range []struct {
				name string
				icon *ui.SVG
				open func()
			}{
				{"General", settingsIcon, d.generalSettings}, {"Keyboard shortcuts", commandKeysIcon, d.shortcuts}, {"Models", botIcon, d.open}, {"Runtime & Agents", pulseIcon, d.runtime}, {"Workspace & permissions", folderIcon, d.workspaceSettings}, {"Terminal", terminalIcon, d.terminalSettings}, {"MCP", plugIcon, d.mcp}, {"Remote & Token", remoteIcon, d.remoteSettings}, {"Advanced", coreIcon, d.advancedSettings},
			} {
				ui.Button("").Label(tr(tab.name)).Style(flat, s.Justify(s.Start), s.NoShrink(true), s.Height(34), s.Gap(9), s.Radius(10), s.TextColor(secondary), s.When(page.title == tab.name, s.Background(canvas), s.TextColor(accent), s.Shadow(s.BoxShadow{Y: 1, Blur: 3, Color: hairline}))).OnClick(func() {
					if tab.name != page.title {
						tab.open()
					}
				}).Children(func() {
					ui.Icon(tab.icon).Style(s.Width(16), s.Height(16))
					ui.Text(tr(tab.name)).Style(s.FontSize(13), s.When(page.title == tab.name, s.FontWeight(s.Medium)))
				})
			}
			ui.Show(func() bool { return !narrow() }, func() {
				ui.Spacer()

				ui.Row().Style(s.Align(s.Center), s.Gap(6), s.Padding(8, 10)).Children(func() {
					ui.Icon(lockIcon).Style(muted)
					ui.Text(tr("Local settings")).Style(muted)
				})
			})
		})
		ui.ScrollView().Style(fill).Children(func() {
			ui.Column().Style(s.Padding(22, 24), s.Gap(16)).Children(func() {
				if page.title == "Models" || page.title == "Runtime & Agents" || page.title == "MCP" {
					d.scopeBar(page.title)
					ui.Box().Style(s.Height(1), s.Background(hairline))
				}
				ui.Text(tr(page.title)).Style(s.FontSize(15.5), strong, s.LetterSpacing(-.2))
				if d.conflict {
					ui.Column().Style(s.Padding(12), s.Gap(8), s.Background(subtle), s.Radius(10)).Children(func() {
						ui.Text(tr("Another client saved changes. Your draft is still here.")).Style(s.TextColor(warnColor))
						ui.Button(tr("Reload saved settings")).OnClick(func() { d.confirmDiscard(page, func() { w.localSettings(d.scope) }) })
					})
				} else if d.changed() {
					ui.Text(tr("Unsaved settings")).Style(muted, s.TextColor(warnColor))
				}
				page.body()
				w.dialogError()
			})
		})
	})
}

func (d *configEditor) scopeBar(page string) {
	w := d.w
	ui.Row().Style(s.Align(s.Center), s.Gap(6), s.When(func() bool { return w.size.Get().Width < 690 }, s.Overflow(s.ScrollX))).Children(func() {
		ui.Row().Style(s.Padding(4), s.Radius(9), s.Background(soft), s.NoShrink(true)).Children(func() {
			tab := func(name, scope string) {
				ui.Button(name).Style(flat, s.FontSize(12.5), s.When(scope == d.scope, s.Background(canvas), strong)).OnClick(func() {
					if scope == d.scope {
						return
					}
					open := (*configEditor).open
					switch page {
					case "Runtime & Agents":
						open = (*configEditor).runtime
					case "MCP":
						open = (*configEditor).mcp
					}
					replace := func() { w.editSettings(scope, open) }
					if d.changed() {
						d.confirmDiscard(w.dialog.Peek(), replace)
					} else {
						replace()
					}
				})
			}
			tab(tr("Defaults"), "")
			if dir := w.target.dir; dir != "" {
				tab(tr("This workspace"), dir)
			}
		})
		ui.Spacer()
		ui.Button(tr("Import config…")).Style(s.FontSize(12.5), s.NoShrink(true)).OnClick(d.importConfig)
	})
}

func (d *configEditor) workspaceSettings() {
	w := d.w
	d.showSection("Workspace & permissions", func() {
		ui.Button(tr("Workspaces")).Menu(w.workspaceMenu)
		if w.peer == nil {
			return
		}
		optionRow(tr("Current workspace"), func() { ui.Text(w.workspaceName).Style(ellipsis) })
		optionRow(tr("Permissions"), func() { ui.Button(w.permissionLabel()).Menu(w.permissionMenu) })
		ui.Button(tr("Context limits")).Disabled(w.blocked).OnClick(w.limits)
		ui.Button(tr("Recovery")).Menu(w.recoveryMenu)
	})
}
func (d *configEditor) terminalSettings() {
	w := d.w
	d.showSection("Terminal", func() {
		ui.Text(tr("Each workspace keeps its shells until you close them or the workspace.")).Style(muted)
		ui.Button(tr("New terminal")).Disabled(func() bool { return w.target.dir == "" || w.remote.Get() }).OnClick(func() {
			w.dismiss()
			w.newShell(nil)
			if w.activeShell.Peek() != nil {
				w.activateTab("terminal")
			}
		})
		for _, tab := range w.shells.Peek() {
			ui.Button(fmt.Sprintf(tr("Shell %d"), tab.number)).OnClick(func() { w.dismiss(); w.selectShell(tab); w.activateTab("terminal") })
		}
	})
}
func (d *configEditor) advancedSettings() {
	d.showSection("Advanced", func() {
		ui.Text(tr("Local settings")).Style(strong)
		ui.Button(tr("Edit JSON")).OnClick(d.advanced)
		ui.Button(tr("Import config…")).OnClick(d.importConfig)
		ui.Button(tr("Reset layout")).OnClick(func() {
			w := d.w
			w.desktop.sidebarWidth.Set(280)
			w.width.Set(648)
			w.studio.ContentWidth = 0
			w.studio.ratio.Set(50)
			w.studio.maximized.Set(false)
			w.reviseLayout()
		})
	})
}
