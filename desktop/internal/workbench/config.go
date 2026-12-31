package workbench

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Only an unsaved editor draft lives here. The service resolves scope,
// validates the whole project, protects credentials and commits atomically.
type configEditor struct {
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
	return &configEditor{w: w, scope: scope, doc: v.Document, view: v, providers: section(models, "providers"), profiles: section(models, "profiles"), servers: servers}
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
		err := client.Local(w.life, w.bundle.Core, "config/get", client.Params{"scope": scope}, &v)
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
	label := tr("Local settings")
	if d.scope != "" {
		label = tr("Workspace settings · ") + filepath.Base(d.scope)
	}
	w.show(label, 660, func() {
		ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
			ui.Text(tr("Models")).Style(strong, s.Grow(1))
			ui.Button(tr("Add provider")).OnClick(func() { d.provider("") })
			ui.Button(tr("Add model")).Disabled(len(d.providers) == 0).OnClick(func() { d.model("", "", client.ProviderModel{}) })
		})
		ui.ScrollView().Style(s.MinHeight(72), s.MaxHeight(256), s.Background(side), s.Radius(9)).Children(func() {
			ui.Column().Style(s.Gap(4), s.Padding(8)).Children(func() {
				if len(d.providers) == 0 {
					ui.Text(tr("Add a provider and its first model, or import a configuration.")).Style(muted, s.Padding(12))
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
			ui.Button(tr("Runtime")).OnClick(d.runtime)
			ui.Button(tr("MCP servers")).OnClick(d.mcp)
			ui.Button(tr("Import…")).OnClick(d.importConfig)
			ui.Button("JSON").OnClick(d.advanced)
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
	p := client.Params{"scope": d.scope}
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
		err := client.Local(w.life, w.bundle.Core, method, p, &saved)
		w.post(w.life, func() {
			d.saving = false
			if err != nil {
				w.notice.Set(err.Error())
				if w.dialog.Peek() == nil {
					d.open()
					w.task.errorText.Set(tr("Save failed · check model settings, credential origin and workspace overrides."))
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
					w.subscription.Refresh()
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
	d.w.show(tr("Runtime"), 520, func() {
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
