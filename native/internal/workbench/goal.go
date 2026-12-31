package workbench

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/afterlune/lune/native/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

var goalIcon = shape("M3 12a9 9 0 1 0 18 0a9 9 0 1 0-18 0M8 12a4 4 0 1 0 8 0a4 4 0 1 0-8 0M12 12l8-8")

func (w *Window) goalBanner(g *client.Goal) {
	ui.Row().Style(s.Background(side), s.Padding(6, 18), s.Align(s.Center), s.Gap(8)).Children(func() {
		ui.Button("").Label("Inspect goal").Style(flat, s.Grow(1), s.MinWidth(0), s.Justify(s.Start)).OnClick(w.goal).Children(func() {
			ui.Text("Goal · "+g.Status+"    "+g.Objective).Style(ellipsis, s.Grow(1))
		})
		if g.Budget != nil {
			ui.Textf("%d / %d", g.TokensUsed, *g.Budget).Style(muted)
		}
		if g.Status == "active" {
			ui.Button("Pause goal").Disabled(w.blocked).OnClick(func() { w.control("goal.pause", nil) })
		}
		if g.Status == "paused" {
			ui.Button("Resume goal").Disabled(w.blocked).OnClick(func() { w.control("goal.resume", nil) })
		}
	})
}

func (w *Window) goal() {
	if v := w.view.Peek(); v == nil || v.Goal == nil {
		w.createGoal("")
		return
	}
	w.show("Session goal", 570, func() {
		ui.Dynamic(func() {
			v := w.view.Get()
			if v == nil || v.Goal == nil {
				ui.Text("No active goal")
				return
			}
			g := v.Goal
			ui.Text(g.Status).Style(s.TextColor(accent), strong)
			details(g.Objective)
			budget := "Unbounded"
			if g.Budget != nil {
				budget = strconv.FormatInt(*g.Budget, 10)
			}
			ui.Text(fmt.Sprintf("%d tokens  ·  %d cached  ·  Budget %s", g.TokensUsed, g.CachedTokens, budget)).Style(muted)
			if g.StopReason != "" {
				ui.Text(g.StopReason).Style(muted)
			}
			ui.Row().Style(s.Gap(6)).Children(func() {
				ui.Button("Edit").Disabled(w.blocked).OnClick(func() {
					w.prompt("Edit goal", "", g.Objective, "Save", func(text string) { w.control("goal.edit", client.Params{"objective": text}) })
				})
				ui.Button("Budget").Disabled(w.blocked).OnClick(func() {
					n := "0"
					if g.Budget != nil {
						n = strconv.FormatInt(*g.Budget, 10)
					}
					w.prompt("Token budget", "Enter 0 to remove the limit.", n, "Save", w.budget)
				})
				if g.Status == "active" {
					ui.Button("Pause").Disabled(w.blocked).OnClick(func() { w.control("goal.pause", nil) })
				} else if g.Status != "complete" {
					ui.Button("Resume").Disabled(w.blocked).OnClick(func() { w.control("goal.resume", nil) })
				}
				ui.Spacer()
				ui.Button("Clear…").Disabled(w.blocked).OnClick(w.clearGoal)
			})
		})
	})
}
func (w *Window) clearGoal() {
	w.confirm("Clear goal", "End this goal and stop its automatic work. Ordinary messages will keep running.", "Clear", func() { w.control("goal.clear", nil) })
}
func parseBudget(raw string) (*int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "0" {
		return nil, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 {
		return nil, fmt.Errorf("enter a nonnegative token budget")
	}
	return &n, nil
}
func (w *Window) budget(raw string) {
	n, err := parseBudget(raw)
	if err != nil {
		w.notice.Set(err.Error())
		return
	}
	w.control("goal.setBudget", client.Params{"tokenBudget": n})
}
func (w *Window) createGoal(initial string) {
	text, budget, automatic := ui.NewSignal(initial), ui.NewSignal(""), ui.NewSignal(false)
	w.show("Create a session goal", 540, func() {
		ui.TextArea(text).Lines(3, 7).Placeholder("What should Lune achieve?").Label("Objective").Focus()
		ui.TextInput(budget).Placeholder("Optional token budget").Label("Token budget")
		ui.Checkbox(automatic, "Do not request interactive decisions")
		ui.Text("All turns in this session count while the goal is active. The service may continue automatically.").Style(muted)
		ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
			ui.Button("Cancel").OnClick(w.dismiss)
			ui.PrimaryButton("Create goal").Disabled(func() bool {
				_, err := parseBudget(budget.Get())
				return err != nil || w.blocked() || strings.TrimSpace(text.Get()) == ""
			}).OnClick(func() {
				n, _ := parseBudget(budget.Peek())
				p := client.Params{"objective": strings.TrimSpace(text.Peek()), "tokenBudget": n, "noInteractiveDecisions": automatic.Peek()}
				w.dismiss()
				w.withSession(func() { w.control("goal.create", p) })
			})
		})
	})
}
