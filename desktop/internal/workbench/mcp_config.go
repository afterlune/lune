package workbench

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func (d *configEditor) mcp() {
	d.w.show(tr("MCP servers"), 560, func() {
		ui.ScrollView().Style(s.MaxHeight(320), s.MinHeight(70)).Children(func() {
			for _, name := range slices.Sorted(maps.Keys(d.servers)) {
				data := object(d.servers, name)
				ui.Row().Style(s.Align(s.Center), s.Padding(5, 0), s.Gap(8)).Children(func() {
					ui.Text(name).Style(ellipsis, strong, s.Grow(1))
					ui.Text(value(data, "transport")).Style(muted)
					ui.Button(tr("Edit")).OnClick(func() { d.server(name) })
					ui.Button(tr("Remove")).OnClick(func() {
						d.w.confirm(tr("Remove MCP server"), name, tr("Remove"), func() {
							delete(d.servers, name)
							d.doc["mcpServers"] = d.servers
							d.mcp()
						})
					})
				})
			}
			if len(d.servers) == 0 {
				ui.Text(tr("No MCP servers in this scope.")).Style(muted)
			}
		})
		ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
			ui.Button(tr("Back")).OnClick(d.open)
			ui.Button(tr("Add server")).OnClick(func() { d.server("") })
		})
	})
}

func jsonField(v any) string {
	if v == nil {
		return ""
	}
	b, _ := json.Marshal(v)
	return string(b)
}
func parseField(text string, dst any) bool {
	return strings.TrimSpace(text) == "" || json.Unmarshal([]byte(text), dst) == nil
}

func (d *configEditor) server(original string) {
	w := d.w
	entry := object(d.servers, original)
	name, kind := ui.NewSignal(original), ui.NewSignal(value(entry, "transport"))
	if kind.Peek() == "" {
		kind.Set("stdio")
	}
	url, metadata := ui.NewSignal(value(entry, "url")), ui.NewSignal(value(entry, "clientMetadataURL"))
	command := ui.NewSignal(value(entry, "command"))
	args, inherit := ui.NewSignal(jsonField(entry["args"])), ui.NewSignal(jsonField(entry["inheritEnv"]))
	overrides := ui.NewSignal(jsonField(entry["toolOverrides"]))
	var kept []string
	_ = parseField(jsonField(entry["keepEnvKeys"]), &kept)
	env := maps.Clone(object(entry, "env"))
	envName, envValue := ui.NewSignal(""), ui.NewSignal("")
	revision := ui.NewSignal(0)
	w.show(tr("MCP server"), 590, func() {
		ui.ScrollView().Style(s.MaxHeight(365)).Children(func() {
			ui.Column().Style(s.Padding(4), s.Gap(8)).Children(func() {
				ui.TextInput(name).ReadOnly(original != "").Placeholder(tr("Server name")).Label(tr("Server name"))
				optionRow(tr("Transport"), func() { ui.Select(kind, []string{"stdio", "streamable-http"}) })
				ui.Show(func() bool { return kind.Get() == "stdio" }, func() {
					ui.TextInput(command).Placeholder(tr("Command")).Label(tr("MCP command"))
					ui.TextArea(args).Lines(1, 3).Placeholder(tr("Arguments · JSON array")).Label(tr("Arguments")).Style(s.MinHeight(34))
					ui.TextInput(inherit).Placeholder(tr("Inherited environment names · JSON array")).Label(tr("Inherited names"))
					ui.Dynamic(func() {
						revision.Get()
						for _, key := range slices.Concat(kept, slices.Sorted(maps.Keys(env))) {
							ui.Row().Style(s.Align(s.Center)).Children(func() {
								ui.Text(key).Style(ellipsis, s.Grow(1))
								iconButton(tr("Remove ")+key, closeIcon, func() {
									kept = slices.DeleteFunc(kept, func(s string) bool { return s == key })
									delete(env, key)
									revision.Set(revision.Peek() + 1)
								})
							})
						}
					})
					ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
						ui.TextInput(envName).Placeholder(tr("Environment key")).Label(tr("Environment key")).Style(s.Grow(1), s.MinWidth(0))
						ui.TextInput(envValue).Password(true).Placeholder(tr("Value")).Label(tr("Environment value")).Style(s.Grow(1), s.MinWidth(0))
						ui.Button(tr("Add")).Disabled(func() bool { return strings.TrimSpace(envName.Get()) == "" }).OnClick(func() {
							key := strings.TrimSpace(envName.Peek())
							kept = slices.DeleteFunc(kept, func(s string) bool { return s == key })
							env[key] = envValue.Peek()
							envName.Set("")
							envValue.Set("")
							revision.Set(revision.Peek() + 1)
						})
					})
				}, func() {
					ui.TextInput(url).Placeholder(tr("Endpoint URL")).Label(tr("Endpoint URL"))
					ui.TextInput(metadata).Placeholder(tr("Client metadata URL")).Label(tr("Client metadata URL"))
				})
				ui.TextArea(overrides).Lines(1, 3).Placeholder(tr("Tool overrides · JSON object")).Label(tr("Tool overrides")).Style(s.MinHeight(34))
			})
		})
		ui.Row().Style(s.Gap(8), s.Justify(s.End)).Children(func() {
			ui.Button(tr("Back")).OnClick(d.mcp)
			ui.PrimaryButton(tr("Apply to draft")).OnClick(func() {
				id := strings.TrimSpace(name.Peek())
				if id == "" || original == "" && d.servers[id] != nil {
					w.task.errorText.Set(tr("Enter a unique server name."))
					return
				}
				data := client.Params{"transport": kind.Peek()}
				var tools map[string]string
				if !parseField(overrides.Peek(), &tools) {
					w.task.errorText.Set(tr("Tool overrides must be a JSON object of strings."))
					return
				}
				if len(tools) > 0 {
					data["toolOverrides"] = tools
				}
				if kind.Peek() == "stdio" {
					var arguments, inheritNames []string
					if strings.TrimSpace(command.Peek()) == "" || !parseField(args.Peek(), &arguments) || !parseField(inherit.Peek(), &inheritNames) {
						w.task.errorText.Set(tr("Enter a command and JSON arrays of strings."))
						return
					}
					if envName.Peek() != "" || envValue.Peek() != "" {
						w.task.errorText.Set(tr("Add or clear the pending environment value first."))
						return
					}
					data["command"] = strings.TrimSpace(command.Peek())
					if len(arguments) > 0 {
						data["args"] = arguments
					}
					if len(inheritNames) > 0 {
						data["inheritEnv"] = inheritNames
					}
					if len(kept) > 0 {
						data["keepEnvKeys"] = kept
					}
					if len(env) > 0 {
						data["env"] = env
					}
				} else {
					if strings.TrimSpace(url.Peek()) == "" {
						w.task.errorText.Set(tr("Enter the MCP endpoint URL."))
						return
					}
					data["url"] = strings.TrimSpace(url.Peek())
					unsetBlank(data, "clientMetadataURL", strings.TrimSpace(metadata.Peek()))
				}
				commit := func() { d.servers[id] = data; d.doc["mcpServers"] = d.servers; d.mcp() }
				if len(kept) > 0 && data["command"] != entry["command"] && data["transport"] == "stdio" {
					w.confirm(tr("Reuse saved environment"), tr("The new command will receive the listed environment variables. Continue?"), tr("Continue"), commit)
				} else {
					commit()
				}
			})
		})
	})
}
