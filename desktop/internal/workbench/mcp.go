package workbench

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type mcpServer struct {
	Name, Transport, LastError string
	Enabled, Connected         bool
	ToolCount                  int
}
type mcpEntry struct {
	Name, Title, Description, URI, URITemplate string
	Arguments                                  []struct {
		Name, Description string
		Required          bool
	}
}

func (w *Window) mcpServers() {
	w.show(tr("MCP servers"), 660, w.mcpPanel)
}
func (w *Window) mcpPanel() {
	ui.DynamicOn(w.ready.Get, func(ready bool) {
		if !ready || w.peer == nil {
			ui.Text(tr("Disconnected")).Style(muted)
			return
		}
		ctx, cancel := context.WithCancel(w.link)
		ui.OnCleanup(cancel)
		servers := ui.NewSignalFunc[[]mcpServer](nil, nil)
		refresh := func() {
			request(w, ctx, func(ctx context.Context, c *client.Client) ([]mcpServer, error) {
				var list []mcpServer
				err := c.Call(ctx, "mcp.servers", nil, &list)
				return list, err
			}, func(list []mcpServer) { servers.Set(list) })
		}
		refresh()
		ui.Column().Style(s.Gap(10), s.Padding(10)).Children(func() {
			ui.Button(tr("Refresh")).OnClick(refresh)
			ui.Dynamic(func() {
				items := servers.Get()
				ui.ScrollView().Style(s.MaxHeight(365), s.MinHeight(70)).Children(func() {
					if len(items) == 0 {
						ui.Text(tr("No servers configured")).Style(muted)
					}
					for _, item := range items {
						ui.Column().Style(s.Gap(6), s.Padding(8)).Children(func() {
							ui.Row().Style(s.Align(s.Center), s.Gap(8), s.Overflow(s.ScrollX)).Children(func() {
								ui.Text(item.Name).Style(strong, ellipsis, s.Grow(1))
								state := tr("Offline")
								if item.Connected {
									state = "Connected"
								}
								ui.Text(fmt.Sprintf(tr("%s · %s · %d tools"), item.Transport, state, item.ToolCount)).Style(muted)
								action, method := tr("Enable"), "mcp.enable"
								if item.Enabled {
									action, method = tr("Disable"), "mcp.disable"
								}
								ui.Button(action).OnClick(func() {
									request(w, w.link, func(ctx context.Context, c *client.Client) (bool, error) {
										return true, c.Call(ctx, method, client.Params{"serverName": item.Name}, nil)
									}, func(bool) { refresh() })
								})
							})
							if item.LastError != "" {
								ui.Text(item.LastError).Style(muted, s.MaxLines(3))
							}
							if item.Enabled && w.selected.Peek() != "" {
								ui.Row().Style(s.Gap(8)).Children(func() {
									ui.Button(tr("Prompts")).OnClick(func() { w.mcpList(item.Name, "mcp.listPrompts") })
									ui.Button(tr("Resources")).OnClick(func() { w.mcpList(item.Name, "mcp.listResources") })
									ui.Button(tr("Templates")).OnClick(func() { w.mcpList(item.Name, "mcp.listResourceTemplates") })
									ui.Button(tr("Read URI")).OnClick(func() { w.resource(item.Name, "") })
								})
							}
						})
					}
				})
				if w.target.dir != "" {
					ui.Button(tr("Configure servers")).OnClick(func() { w.dismiss(); w.localSettings(w.target.dir) })
				}
			})
		})
	})
}

func (w *Window) mcpList(server, method string) {
	id := w.selected.Peek()
	w.dismiss()
	request(w, w.session, func(ctx context.Context, c *client.Client) ([]mcpEntry, error) {
		var entries []mcpEntry
		err := c.Call(ctx, method, client.Params{"sessionId": id, "serverName": server}, &entries)
		return entries, err
	}, func(items []mcpEntry) {
		w.show(server, 580, func() {
			ui.ScrollView().Style(s.MaxHeight(345), s.MinHeight(70)).Children(func() {
				if len(items) == 0 {
					ui.Text(tr("No items")).Style(muted)
				}
				for _, item := range items {
					title := item.Name
					if item.Title != "" {
						title = item.Title
					}
					if title == "" {
						title = item.URI + item.URITemplate
					}
					ui.Button(title).Style(flat, s.Justify(s.Start)).OnClick(func() {
						if method == "mcp.listPrompts" {
							w.promptMCP(server, item)
						} else {
							w.resource(server, item.URI+item.URITemplate)
						}
					})
					if item.Description != "" {
						ui.Text(item.Description).Style(muted)
					}
				}
			})
			ui.Button(tr("Back")).OnClick(w.mcpServers)
		})
	})
}
func (w *Window) promptMCP(server string, entry mcpEntry) {
	w.show(entry.Name, 540, func() {
		args := map[string]*ui.Signal[string]{}
		ui.ScrollView().Style(s.MaxHeight(330)).Children(func() {
			for _, arg := range entry.Arguments {
				v := ui.NewSignal("")
				args[arg.Name] = v
				ui.Text(arg.Description).Style(muted)
				ui.TextInput(v).Label(arg.Name).Placeholder(arg.Name)
			}
		})
		ui.Button(tr("Preview prompt")).OnClick(func() {
			p := client.Params{}
			for _, arg := range entry.Arguments {
				val := args[arg.Name].Peek()
				if arg.Required && strings.TrimSpace(val) == "" {
					w.task.errorText.Set(tr("Required · ") + arg.Name)
					return
				}
				if val != "" {
					p[arg.Name] = val
				}
			}
			w.dismiss()
			w.readMCP(entry.Name, "mcp.getPrompt", client.Params{"serverName": server, "promptName": entry.Name, "arguments": p})
		})
	})
}

func (w *Window) resource(server, uri string) {
	w.prompt(tr("Resource URI"), server, uri, tr("Read"), func(text string) {
		w.readMCP(server, "mcp.readResource", client.Params{"serverName": server, "uri": text})
	})
}
func (w *Window) readMCP(name, method string, p client.Params) {
	p["sessionId"] = w.selected.Peek()
	request(w, w.session, func(ctx context.Context, c *client.Client) (string, error) {
		var raw json.RawMessage
		if err := c.Call(ctx, method, p, &raw); err != nil {
			return "", err
		}
		if method == "mcp.getPrompt" {
			if text := promptContent(raw); text != "" {
				return text, nil
			}
		}
		return pretty(raw), nil
	}, func(text string) {
		w.show(name, 620, func() {
			details(text)
			ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
				ui.Button(tr("Copy")).OnClick(func() { w.ui.Clipboard().SetText(text) })
				ui.PrimaryButton(tr("Insert in draft")).OnClick(func() {
					w.dismiss()
					if w.input.Peek() != "" {
						text = "\n" + text
					}
					w.input.Set(w.input.Peek() + text)
				})
			})
		})
	})
}

func promptContent(raw json.RawMessage) string {
	var result struct {
		Input       json.RawMessage
		Description string
	}
	if json.Unmarshal(raw, &result) != nil {
		return ""
	}
	if len(result.Input) > 0 && result.Input[0] == '"' {
		return content(result.Input)
	}
	var items []struct{ Content json.RawMessage }
	if json.Unmarshal(result.Input, &items) != nil {
		var parts struct {
			Text  string
			Items []struct{ Content json.RawMessage }
		}
		if json.Unmarshal(result.Input, &parts) == nil {
			if parts.Text != "" {
				return parts.Text
			}
			items = parts.Items
		}
	}
	var messages []string
	for _, msg := range items {
		if text := content(msg.Content); text != "" {
			messages = append(messages, text)
		}
	}
	if len(messages) > 0 {
		return strings.Join(messages, "\n\n")
	}
	return result.Description
}
