// This program runs twice in an unrelated module. The first process stops at
// a committed tool call. The second must observe its result and start a new turn.
package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/access"
	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/tools"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}
func main() {
	ctx := context.Background()
	db, err := sqlite.Open(ctx, "state", sqlite.Options{Exclusive: true})
	check(err)
	defer func() { check(db.Close()) }()
	set, defaults, err := tools.Default(tools.ToolsetOptions{Workspace: "workspace", StateDir: "state"})
	check(err)
	defer set.Close(ctx)
	cfg := lune.Config{Store: db.Session(), Defaults: defaults, Authorize: access.ReadOnly.Authorize, Model: lune.ModelFunc(next)}
	if os.Args[1] == "start" {
		cfg.Limits.MaxSteps = 1
		s, err := lune.NewSession(cfg)
		check(err)
		r, err := s.Run(ctx, "read")
		check(err)
		if r.Status != lune.StatusBudget {
			panic("expected a pending tool call")
		}
		check(os.WriteFile("session", []byte(s.ID()), 0600))
		check(s.Close())
		return
	}
	id, err := os.ReadFile("session")
	check(err)
	s, err := lune.OpenSession(ctx, string(id), cfg)
	check(err)
	defer s.Close()
	e, err := s.Resume(ctx)
	check(err)
	r, err := e.Wait(ctx)
	check(err)
	if r.Answer != "observed" {
		panic("lost pending tool")
	}
	r, err = s.Run(ctx, "again")
	check(err)
	if r.Answer != "done" {
		panic("lost previous turn")
	}
}

func next(_ context.Context, r lune.Request) (lune.Turn, error) {
	switch len(r.Context) {
	case 1:
		return lune.Turn{Calls: []lune.Call{{ID: "read", Name: "read_file", Input: `{"path":"sample","start_line":null,"limit":null}`}}}, nil
	case 2:
		if strings.Contains(r.Context[1].Output.Display(), "external-consumer") {
			return lune.Turn{Text: "observed"}, nil
		}
	case 4:
		if r.Context[2].Final == "observed" && r.Context[3].User.Display() == "again" {
			return lune.Turn{Text: "done"}, nil
		}
	}
	return lune.Turn{}, fmt.Errorf("unexpected context of length %d", len(r.Context))
}
