package workbench

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

var protocols = []string{"responses", "chat-completions", "anthropic-messages", "gemini-native"}
var presets = []struct{ name, protocol, base string }{
	{"openai", "responses", "https://api.openai.com/v1"},
	{"anthropic", "anthropic-messages", "https://api.anthropic.com"},
	{"deepseek", "responses", "https://api.deepseek.com"},
	{"openrouter", "chat-completions", "https://openrouter.ai/api/v1"},
	{"ollama", "chat-completions", "http://127.0.0.1:11434/v1"},
}

func (d *configEditor) provider(original string) {
	w := d.w
	existing := object(d.providers, original)
	name := ui.NewSignal(original)
	proto := ui.NewSignal(value(existing, "protocol"))
	if proto.Peek() == "" {
		proto.Set("responses")
	}
	base := ui.NewSignal(value(existing, "baseURL"))
	key, env := ui.NewSignal(""), ui.NewSignal(value(existing, "apiKeyEnv"))
	clearKey, busy := ui.NewSignal(false), ui.NewSignal(false)
	compaction := ui.NewSignal(fieldText(existing, "serverCompaction"))
	if compaction.Peek() == "" {
		compaction.Set("default")
	}
	result := ui.NewSignal("")
	var revision uint64
	document := func() (string, client.Params, error) {
		id := strings.TrimSpace(name.Peek())
		if id == "" || strings.TrimSpace(base.Peek()) == "" {
			return "", nil, errors.New(tr("enter a provider name and base URL"))
		}
		if _, exists := d.providers[id]; id != original && exists {
			return "", nil, errors.New(tr("provider already exists"))
		}
		p := maps.Clone(existing)
		p["protocol"], p["baseURL"] = proto.Peek(), strings.TrimSpace(base.Peek())
		if compaction.Peek() != "default" && proto.Peek() == "responses" {
			p["serverCompaction"] = compaction.Peek() == "true"
		} else {
			delete(p, "serverCompaction")
		}
		switch {
		case clearKey.Peek():
			p["apiKey"] = ""
			delete(p, "apiKeyEnv")
			delete(p, "apiKeyKeyringRef")
		case strings.TrimSpace(key.Peek()) != "":
			if strings.TrimSpace(env.Peek()) != "" {
				return "", nil, errors.New(tr("choose a key or an environment variable"))
			}
			p["apiKey"] = strings.TrimSpace(key.Peek())
			delete(p, "apiKeyEnv")
			delete(p, "apiKeyKeyringRef")
		case strings.TrimSpace(env.Peek()) != "":
			p["apiKeyEnv"] = strings.TrimSpace(env.Peek())
			delete(p, "apiKey")
			delete(p, "apiKeyKeyringRef")
		case value(existing, "apiKey") != "" && (value(existing, "baseURL") != p["baseURL"] || value(existing, "protocol") != p["protocol"]):
			return "", nil, errors.New(tr("Endpoint changed · enter a new credential or explicitly clear it"))
		case value(existing, "apiKeyEnv") != "":
			return "", nil, errors.New(tr("enter a credential or explicitly clear it"))
		}
		return id, p, nil
	}
	test := func() {
		id, p, err := document()
		if err != nil {
			w.task.errorText.Set(err.Error())
			return
		}
		req := client.Params{"scope": d.scope, "provider": id}
		for _, k := range []string{"baseURL", "protocol", "apiKey", "apiKeyEnv"} {
			if v, ok := p[k]; ok {
				req[k] = v
			}
		}
		busy.Set(true)
		result.Set("")
		w.task.errorText.Set("")
		form := w.dialog.Peek()
		version := revision
		go func() {
			var report client.TestResult
			err := w.bundle.Core.Request(w.life, "providers/test", req, &report)
			w.post(w.life, func() {
				if w.dialog.Peek() != form {
					return
				}
				busy.Set(false)
				if version != revision {
					return
				}
				if err != nil || !report.OK {
					w.task.errorText.Set(tr("Provider test failed · check the address and credentials"))
					return
				}
				result.Set(fmt.Sprintf(tr("Catalog reachable · %d models · %d ms · inference not tested"), len(report.Models), report.DurationMs))
			})
		}()
	}
	w.show(tr("Model provider"), 575, func() {
		ui.Watch(func() [2]string { return [2]string{strings.TrimSpace(base.Get()), proto.Get()} }, func(_, _ [2]string) {
			if key.Peek() != "" || env.Peek() != "" {
				key.Set("")
				env.Set("")
				w.task.errorText.Set(tr("Endpoint changed · enter a new credential or explicitly clear it"))
			}
		})
		ui.Effect(func() {
			_ = name.Get()
			_ = proto.Get()
			_ = base.Get()
			_ = key.Get()
			_ = env.Get()
			_ = clearKey.Get()
			revision++
			result.Set("")
		})
		ui.ScrollView().Style(s.MaxHeight(400)).Children(func() {
			ui.Column().Style(s.Gap(10), s.Padding(4)).Children(func() {
				if original == "" {
					ui.Button(tr("Use preset")).Menu(func(m *ui.Menu) {
						for _, provider := range presets {
							m.Item(provider.name).OnClick(func() {
								name.Set(provider.name)
								proto.Set(provider.protocol)
								base.Set(provider.base)
								key.Set("")
								env.Set("")
								result.Set("")
							})
						}
					})
				}
				ui.TextInput(name).ReadOnly(original != "").Label(tr("Provider name")).Placeholder(tr("Provider name"))
				optionRow(tr("Protocol"), func() { ui.Select(proto, protocols) })
				ui.TextInput(base).Label(tr("Base URL")).Placeholder(tr("Base URL"))
				ui.Show(func() bool { return proto.Get() == "responses" }, func() {
					optionRow(tr("Server compaction"), func() { ui.Select(compaction, []string{"default", "true", "false"}) })
				})
				if slices.Contains(d.view.SavedKeys, original) || existing["apiKey"] != nil {
					ui.Text(tr("Leave the key blank to keep the stored credential.")).Style(muted)
				}
				ui.TextInput(key).Password(true).Placeholder(tr("New API key")).Label(tr("API key")).Disabled(clearKey)
				ui.TextInput(env).Placeholder(tr("Or name of environment variable")).Label(tr("API key environment variable")).Disabled(clearKey)
				ui.Checkbox(clearKey, tr("Clear credential"))
				ui.Row().Style(s.Align(s.Center), s.Gap(10)).Children(func() {
					ui.Button(tr("Test connection")).OnClick(test).Disabled(busy)
					ui.Text(result).Style(muted)
					ui.Spacer()
					if original != "" {
						ui.Button(tr("Remove provider…")).OnClick(func() {
							w.confirm(tr("Remove provider"), tr("Remove this provider and its model profiles from the settings draft?"), tr("Remove"), func() {
								for name := range d.profiles {
									if value(object(d.profiles, name), "provider") == original {
										d.removeModel(name)
									}
								}
								delete(d.providers, original)
								d.open()
							})
						})
					}
				})
			})
		})
		d.backApply(func() {
			id, provider, err := document()
			if err != nil {
				w.task.errorText.Set(err.Error())
				return
			}
			d.providers[id] = provider
			if original == "" {
				d.model("", id, client.ProviderModel{})
				return
			}
			d.open()
		})
	})
}

func (d *configEditor) removeModel(name string) {
	delete(d.profiles, name)
	m := section(d.doc, "models")
	if value(m, "defaultProfile") == name {
		delete(m, "defaultProfile")
	}
}

func (d *configEditor) model(original, provider string, choice client.ProviderModel) {
	w := d.w
	current := object(d.profiles, original)
	choices := slices.Sorted(maps.Keys(d.providers))
	if provider == "" && len(choices) > 0 {
		provider = choices[0]
	}
	selected := ui.NewSignal(provider)
	name := ui.NewSignal(original)
	id := ui.NewSignal(value(current, "model"))
	display := ui.NewSignal(value(current, "displayName"))
	window, output := ui.NewSignal(fieldText(current, "contextWindow")), ui.NewSignal(fieldText(current, "maxOutputTokens"))
	images, sound, video := ui.NewSignal(current["supportsInputImages"] == true), ui.NewSignal(current["supportsInputAudio"] == true), ui.NewSignal(current["supportsInputVideo"] == true)
	if choice.ID != "" {
		id.Set(choice.ID)
		name.Set(choice.ID)
		display.Set(choice.DisplayName)
		if choice.ContextWindow > 0 {
			window.Set(number(&choice.ContextWindow))
		}
		if choice.MaxOutputTokens > 0 {
			output.Set(number(&choice.MaxOutputTokens))
		}
		images.Set(choice.SupportsInputImages)
		sound.Set(choice.SupportsInputAudio)
		video.Set(choice.SupportsInputVideo)
	}
	models := section(d.doc, "models")
	makeDefault := ui.NewSignal(len(d.profiles) == 0 && len(d.view.InheritedProfiles) == 0 || original != "" && value(models, "defaultProfile") == original)
	w.show(tr("Model profile"), 560, func() {
		ui.ScrollView().Style(s.MaxHeight(392)).Children(func() {
			ui.Column().Style(s.Gap(9), s.Padding(4)).Children(func() {
				optionRow(tr("Provider"), func() { ui.Select(selected, choices) })
				ui.TextInput(id).Label(tr("Model ID")).Placeholder(tr("Model ID"))
				ui.TextInput(name).Label(tr("Profile name")).Placeholder(tr("Profile name · defaults to model ID"))
				ui.TextInput(display).Label(tr("Display name")).Placeholder(tr("Display name"))
				optionRow(tr("Context window"), func() { ui.TextInput(window).Label(tr("Context window")).Placeholder(tr("Auto")).Style(s.Width(155)) })
				optionRow(tr("Maximum output"), func() { ui.TextInput(output).Label(tr("Maximum output")).Placeholder(tr("Auto")).Style(s.Width(155)) })
				ui.Row().Style(s.Gap(18)).Children(func() {
					ui.Checkbox(images, tr("Images"))
					ui.Checkbox(sound, tr("Audio"))
					ui.Checkbox(video, tr("Video"))
				})
				ui.Checkbox(makeDefault, tr("Use as default"))
				if original != "" {
					ui.Button(tr("Remove model")).OnClick(func() { d.removeModel(original); d.open() })
				}
			})
		})
		d.backApply(func() {
			profile := strings.TrimSpace(name.Peek())
			if profile == "" {
				profile = strings.TrimSpace(id.Peek())
			}
			if strings.TrimSpace(id.Peek()) == "" || selected.Peek() == "" {
				w.task.errorText.Set(tr("Choose a provider and enter a model ID."))
				return
			}
			if _, exists := d.profiles[profile]; exists && profile != original {
				w.task.errorText.Set(tr("Profile name already in use."))
				return
			}
			next := maps.Clone(current)
			next["model"], next["provider"] = strings.TrimSpace(id.Peek()), selected.Peek()
			unsetBlank(next, "displayName", strings.TrimSpace(display.Peek()))
			next["supportsInputImages"], next["supportsInputAudio"], next["supportsInputVideo"] = images.Peek(), sound.Peek(), video.Peek()
			for key, text := range map[string]string{"contextWindow": window.Peek(), "maxOutputTokens": output.Peek()} {
				n, err := parseLimit(text)
				if err != nil {
					w.task.errorText.Set(err.Error())
					return
				}
				if n == 0 {
					delete(next, key)
				} else {
					next[key] = n
				}
			}
			if profile != original && original != "" {
				d.removeModel(original)
			}
			d.profiles[profile] = next
			if makeDefault.Peek() {
				models["defaultProfile"] = profile
			} else if value(models, "defaultProfile") == profile {
				delete(models, "defaultProfile")
			}
			d.open()
		})
	})
}

func (d *configEditor) discover(name string) {
	w := d.w
	// Query the saved provider through the service. Unsaved endpoint changes
	// require an explicit connection test in the provider editor.
	current := w.dialog.Peek()
	go func() {
		var list struct{ Models []client.ProviderModel }
		err := w.bundle.Core.Request(w.life, "providers/models", client.Params{"scope": d.scope, "provider": name}, &list)
		w.post(w.life, func() {
			if w.dialog.Peek() != current {
				return
			}
			if err != nil {
				w.task.errorText.Set(tr("Cannot list models · save the provider and check its credentials."))
				return
			}
			query := ui.NewSignal("")
			w.show(tr("Available models"), 580, func() {
				ui.SearchField(query).Placeholder(tr("Filter models")).Focus()
				options := ui.NewMemoFunc(func() []client.ProviderModel {
					q := strings.ToLower(query.Get())
					var matches []client.ProviderModel
					for _, m := range list.Models {
						if strings.Contains(strings.ToLower(m.ID+" "+m.DisplayName), q) {
							matches = append(matches, m)
						}
					}
					return matches
				}, slices.Equal)
				ui.List(options, func(m client.ProviderModel) string { return m.ID }, func(m client.ProviderModel, _ ui.ListRow) {
					ui.Button(m.ID).Style(flat, s.Grow(1), s.Justify(s.Start)).OnClick(func() { d.model("", name, m) })
				}).Style(s.Height(285))
				ui.Button(tr("Back")).OnClick(d.open)
			})
		})
	}()
}
