package workbench

import (
	"context"
	"slices"
	"strings"
	"unicode"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type action struct{ name, description, shortcut, capability string }

var actions = []action{
	{"/new", "New session", "", ""},
	{"/plan", "Plan mode", "", "turn.plan"},
	{"/files", "Open workspace files", "", "workspace.files"},
	{"/git", "Git", "", ""},
	{"/tasks", "Task center", "", ""},
	{"/drafts", "Recovery center", "", ""},
	{"/automations", "Automations", "", ""},
	{"/isolate", "Execution location", "", ""},
	{"/review", "Review changes", "", "review.workspace"},
	{"/task-diff", "Task changes", "", "turn.changes"},
	{"/diagnose", "Diagnose task", "", "task.diagnose"},
	{"/back", "Return to source", "", ""},
	{"/apply", "Review report for handoff", "", ""},
	{"/agents", "Activity", "/agent", ""},
	{"/goal", "Session goal", "", "goal.manage"},
	{"/ps", "Commands", "", "command.control"},
	{"/terminal", "Terminal", "/term", ""},
	{"/logs", "Command output", "", "command.resolve"},
	{"/stop-cmd", "Stop command", "", "command.stopMatching"},
	{"/mcp", "MCP servers", "", "mcp.inspect"},
	{"/model", "Choose model", "", ""},
	{"/effort", "Reasoning effort", "", ""},
	{"/permissions", "Permissions", "/perm", "permission.manage"},
	{"/recovery", "Recovery", "", ""},
	{"/compact", "Compact context", "", "session.compact"},
	{"/rewind", "Rewind session", "", "session.rewind"},
	{"/fork", "Fork session", "", "session.fork"},
	{"/title", "Rename session", "/rename", ""},
	{"/archive", "Archive session", "", ""},
	{"/drop", "Delete session", "/delete", ""},
	{"/export", "Export Markdown", "", ""},
	{"/stop", "Stop task", "", "turn.pause"},
	{"/cancel-queue", "Cancel waiting inputs", "", "turn.cancelWaiting"},
	{"/status", "Usage and status", "", ""},
	{"/context", "Context limits", "", ""},
	{"/theme", "Theme", "", ""},
	{"/lang", "Language", "", ""},
	{"/help", "All commands", "", ""},
	{"/settings", "Local settings", "", ""},
	{"/quick", "Quick window", "", ""},
}

func (w *Window) available(a action) bool {
	if a.name == "/tasks" {
		return w.bundle.Core != nil
	}
	if a.name == "/git" || a.name == "/isolate" {
		return w.peer.Workspace() != nil
	}
	if a.name == "/terminal" {
		return !w.remote.Get()
	}
	return a.capability == "" || w.peer == nil || slices.Contains(w.peer.Hello.Capabilities, a.capability)
}

func (w *Window) actions(query string) []action {
	query = strings.TrimPrefix(strings.ToLower(query), "/")
	var out, other []action
	for _, a := range actions {
		if !w.available(a) {
			continue
		}
		if strings.HasPrefix(a.name, "/"+query) || strings.HasPrefix(a.shortcut, "/"+query) {
			out = append(out, a)
		} else if strings.Contains(a.name, query) || strings.Contains(a.shortcut, query) || strings.Contains(strings.ToLower(tr(a.description)), query) {
			other = append(other, a)
		}
	}
	return append(out, other...)
}

func parseAction(text string) (action, string) {
	if strings.HasPrefix(text, "/") {
		token, rest := text, ""
		if i := strings.IndexFunc(text, unicode.IsSpace); i >= 0 {
			token, rest = text[:i], strings.TrimSpace(text[i:])
		}
		token = strings.ToLower(token)
		for _, a := range actions {
			if token == a.name || token == a.shortcut {
				return a, rest
			}
		}
	}
	return action{}, ""
}

type paletteItem struct{ kind, value, label string }

func (w *Window) paletteItems(query string) []paletteItem {
	query = strings.ToLower(strings.TrimSpace(query))
	var items []paletteItem
	for _, a := range w.actions(query) {
		items = append(items, paletteItem{"command", a.name, tr(a.description)})
	}
	if strings.HasPrefix(query, "/") {
		return items
	}
	// Keep navigation within keyboard reach even with an empty query.
	split := min(6, len(items))
	tail := slices.Clone(items[split:])
	items = items[:split]
	shown := 0
	for _, session := range w.sessions.Get() {
		title := sessionTitle(session)
		if !session.Archived && strings.Contains(strings.ToLower(title+" "+session.ID), query) {
			items = append(items, paletteItem{"session", session.ID, title})
			shown++
			if shown == 6 {
				break
			}
		}
	}
	for _, space := range w.nav.spaces.Get() {
		if space.Path != "" && strings.Contains(strings.ToLower(space.Name+" "+space.Path), query) {
			items = append(items, paletteItem{"workspace", space.Path, space.Path})
		}
	}
	if query != "" {
		if index := w.tree.index.Get(); index != nil {
			for _, file := range matchPaths(index.files, query) {
				items = append(items, paletteItem{"file", file, file})
			}
		}
	}
	for _, section := range []string{"Models", "Runtime", "MCP servers", "Remote service", "Appearance"} {
		label := tr(section)
		if strings.Contains(strings.ToLower(section+" "+tr("Settings")+" "+label), query) {
			items = append(items, paletteItem{"settings", section, label})
		}
	}
	return append(items, tail...)
}

func (w *Window) palette() {
	query, choice := ui.NewSignal(""), ui.NewSignal(0)
	w.show(tr("Commands"), 540, func() {
		items := ui.NewMemoFunc(func() []paletteItem { return w.paletteItems(query.Get()) }, slices.Equal)
		var list *ui.ListElement[paletteItem, string]
		selectAction := func(a paletteItem) {
			w.dismiss()
			switch a.kind {
			case "command":
				w.run(a.value, "")
			case "settings":
				switch a.value {
				case "Appearance":
					w.appearance()
				case "Models":
					w.localSettings("")
				case "MCP servers":
					w.editSettings("", (*configEditor).mcp)
				case "Runtime":
					w.editSettings("", (*configEditor).runtime)
				case "Remote service":
					w.remoteForm(platform.Remote{}, false)
				}
			case "session":
				if w.selected.Peek() != a.value {
					w.selectSession(a.value)
				}
			case "workspace":
				if w.target.dir != a.value {
					w.open(a.value)
				}
			case "file":
				w.run("/files", a.value)
			}
		}
		hint := tr("Search commands, sessions, workspaces and files")
		ui.SearchField(query).Placeholder(hint).
			OnChange(func() {
				choice.Set(0)
				list.ScrollTo(0, 0)
				if q := strings.TrimSpace(query.Peek()); q != "" && !strings.HasPrefix(q, "/") {
					w.loadPathIndex()
				}
			}).
			OnTextKey(func(k ui.TextKey) bool {
				if k.Key != ui.KeyUp && k.Key != ui.KeyDown {
					return false
				}
				n := len(items.Get())
				if n == 0 {
					return true
				}
				delta := 1
				if k.Key == ui.KeyUp {
					delta = -1
				}
				i := (choice.Peek() + delta + n) % n
				choice.Set(i)
				list.ScrollTo(i, 0)
				return true
			}).OnSubmit(func() {
			if i, l := choice.Peek(), items.Get(); i >= 0 && i < len(l) {
				selectAction(l[i])
			}
		}).Label(hint).Focus()
		list = ui.List(items, func(a paletteItem) string { return a.kind + ":" + a.value }, func(a paletteItem, row ui.ListRow) {
			name := a.value
			switch a.kind {
			case "settings":
				name = tr("Settings")
			case "file":
				name = tr("File")
			case "workspace":
				name = tr("Workspace")
			case "session":
				name = tr("Session")
			}
			paletteButton(name, a.label, func() bool { return row.Index() == choice.Get() }, func() { selectAction(a) })
		}).RowStyle(s.Padding(0)).Style(s.Height(305))
	})
}

func paletteButton(name, label string, active func() bool, click func()) {
	ui.Button("").Label(name).Style(flat, s.Grow(1), s.Justify(s.Start), s.MinWidth(0), s.When(active, s.Background(tint))).OnClick(click).Children(func() {
		ui.Text(name).Style(s.Width(134), strong)
		ui.Text(label).Style(ellipsis, muted, s.Grow(1))
	})
}

func (w *Window) slashList() {
	ui.Dynamic(func() {
		matches := w.suggestions.Get()
		if len(matches) == 0 {
			return
		}
		i := w.suggestIndex.Get()
		first := max(0, min(i-2, len(matches)-4))
		for j := first; j < min(len(matches), first+4); j++ {
			ui.Row().Style(s.Height(29)).Children(func() {
				paletteButton(matches[j].name, tr(matches[j].description), func() bool { return i == j }, func() { w.complete(j) })
			})
		}
	})
}
func (w *Window) inputChanged() {
	if w.firstInput != nil {
		w.firstInput()
		w.firstInput = nil
	}
	text := w.input.Peek()
	if strings.HasPrefix(text, "/") && !strings.ContainsAny(text, " \n\t") {
		w.suggestIndex.Set(0)
		w.suggestions.Set(w.actions(text))
		w.tree.matches.Set(nil)
		return
	}
	w.suggestions.Set(nil)
	w.candidates()
}
func (w *Window) complete(i int) {
	items := w.suggestions.Peek()
	if i < 0 || i >= len(items) {
		return
	}
	field := w.composerInput
	field.ReplaceText(0, len([]rune(w.input.Peek())), items[i].name+" ")
	field.Focus()
	w.suggestions.Set(nil)
}
func (w *Window) slashKey(k ui.TextKey) bool {
	list := w.suggestions.Peek()
	if len(list) == 0 || k.Mods != 0 {
		return false
	}
	n, i := len(list), w.suggestIndex.Peek()
	switch k.Key {
	case ui.KeyUp:
		w.suggestIndex.Set((i + n - 1) % n)
	case ui.KeyDown:
		w.suggestIndex.Set((i + 1) % n)
	case ui.KeyTab:
		w.complete(i)
	case ui.KeyEscape:
		w.suggestions.Set(nil)
	case ui.KeyEnter:
		if a, _ := parseAction(w.input.Peek()); i == 0 && a.name != "" {
			return false
		}
		if i >= len(list) {
			return true
		}
		w.complete(i)
	default:
		return false
	}
	return true
}

func (w *Window) chooseValue(title string, values []string, apply func(string)) {
	w.show(title, 390, func() {
		ui.ScrollView().Style(s.MaxHeight(315)).Children(func() {
			for _, v := range values {
				ui.Button(tr(v)).Style(flat, s.Justify(s.Start)).OnClick(func() { w.dismiss(); apply(v) })
			}
		})
	})
}

func (w *Window) run(command, arg string) {
	v := w.view.Peek()
	id := w.selected.Peek()
	invalid := func() { w.notice.Set(tr("Invalid argument for ") + command) }
	if arg != "" && (command == "/stop" || command == "/ps" || (command == "/stop-cmd" || command == "/task-diff") && strings.IndexFunc(arg, unicode.IsSpace) >= 0) {
		invalid()
		return
	}
	switch command {
	case "/drafts":
		w.recoveryCenter()
		return
	case "/automations":
		w.automations()
		return
	case "/tasks":
		w.taskCenter()
		return
	case "/isolate":
		w.isolations()
		return
	case "/git":
		if arg != "" {
			invalid()
			return
		}
		w.openPanel("git")
		return
	case "/help":
		w.palette()
		return
	case "/settings":
		w.localSettings("")
		return
	case "/quick":
		w.toggleQuick()
		return
	case "/theme":
		if arg == "" {
			w.appearance()
			return
		}
		if !slices.Contains([]string{"system", "light", "dark"}, arg) {
			invalid()
			return
		}
		p := w.preferences()
		p.Theme = arg
		if err := w.applyPreferences(p); err != nil {
			w.notice.Set(err.Error())
		}
		return
	case "/lang":
		switch arg {
		case "":
			w.appearance()
		case "zh":
			mygo.App.SetLocale("zh-Hans")
		case "en":
			mygo.App.SetLocale("en")
		default:
			invalid()
		}
		return
	case "/new":
		w.newSession()
		return
	case "/stop":
		w.stop()
		return
	}
	if w.peer == nil || !w.ready.Peek() {
		w.notice.Set(tr("Connect to a workspace first"))
		return
	}
	switch command {
	case "/plan":
		if arg == "" {
			w.task.plan.Set(!w.task.plan.Peek())
		} else {
			w.task.plan.Set(true)
			w.input.Set(arg)
			w.sendText(false)
		}
	case "/files":
		w.openPanel("files")
		if arg != "" {
			w.previewFile(arg)
		}
	case "/review":
		w.analyze("review", arg)
	case "/diagnose":
		w.analyze("diagnosis", "")
	case "/terminal":
		if w.remote.Peek() {
			w.notice.Set(tr("Terminals require a local workspace"))
			return
		}
		w.openPanel("terminal")
	case "/mcp":
		sub, server, _ := strings.Cut(arg, " ")
		if arg == "" || arg == "list" {
			w.mcpServers()
			return
		}
		if (sub != "enable" && sub != "disable") || server == "" {
			invalid()
			return
		}
		method := "mcp.enable"
		if sub == "disable" {
			method = "mcp.disable"
		}
		request(w, w.link, func(ctx context.Context, c *client.Client) (bool, error) {
			return true, c.Call(ctx, method, client.Params{"serverName": strings.TrimSpace(server)}, nil)
		}, func(bool) { w.mcpServers() })
	case "/model":
		if arg == "" {
			w.chooseModel()
			return
		}
		if !slices.ContainsFunc(w.selection.models.Peek(), func(m client.Model) bool { return m.Profile == arg }) {
			invalid()
			return
		}
		w.setOption("modelProfile", arg)
	case "/effort", "/permissions", "/recovery":
		values, field := efforts, "reasoningEffort"
		if command == "/permissions" {
			values, field = w.selection.permissions.Peek().Modes, "permissionMode"
		}
		if command == "/recovery" {
			values, field = recoveries, "recovery"
		}
		apply := func(v string) {
			if !slices.Contains(values, v) {
				invalid()
				return
			}
			if v == "default" {
				v = ""
			}
			w.setOption(field, v)
		}
		if arg == "" {
			w.chooseValue(command, values, apply)
		} else {
			apply(arg)
		}
	case "/goal":
		sub, rest, _ := strings.Cut(arg, " ")
		switch sub {
		case "":
			w.goal()
		case "pause":
			w.control("goal.pause", nil)
		case "resume":
			w.control("goal.resume", nil)
		case "clear":
			w.clearGoal()
		case "budget":
			if rest == "none" {
				rest = "0"
			}
			if rest == "" {
				invalid()
				return
			}
			w.budget(rest)
		case "edit":
			if rest == "" {
				invalid()
				return
			}
			w.control("goal.edit", client.Params{"objective": rest})
		default:
			w.createGoal(arg)
		}
	case "/context":
		w.limits()
	default:
		if v == nil {
			w.notice.Set(tr("Choose a session first"))
			return
		}
		switch command {
		case "/back", "/apply":
			if a := v.Session.Analysis; a == nil {
				w.notice.Set(tr("No analysis is open"))
			} else if command == "/back" {
				w.returnSource(a.SourceSessionID)
			} else {
				w.report()
			}
		case "/task-diff":
			w.showTurnChanges(arg, "")
		case "/agents":
			w.agents(arg)
		case "/ps":
			w.openPanel("commands")
		case "/logs":
			w.logs(arg)
		case "/stop-cmd":
			w.stopMatching(arg)
		case "/compact":
			w.compact()
		case "/rewind":
			if arg == "" {
				w.rewind()
			} else {
				w.previewRewind(arg)
			}
		case "/fork":
			w.fork(id)
		case "/title":
			if arg == "" {
				w.rename(v.Session)
			} else {
				w.manage(id, "session.setTitle", client.Params{"title": arg})
			}
		case "/archive":
			w.manage(id, "session.setArchived", client.Params{"archived": !v.Session.Archived})
		case "/drop":
			w.deleteSession(v.Session)
		case "/export":
			w.export(id)
		case "/cancel-queue":
			ids := v.Waiting()
			if arg == "" && len(ids) > 0 {
				ids = ids[len(ids)-1:]
			} else if arg != "" && arg != "all" {
				invalid()
				return
			}
			w.cancelWaiting(ids)
		case "/status":
			w.usage()
		}
	}
}
