package lune_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/afterlune/lune"
)

func TestDenialSkipsUnstartedCallsAcrossConcurrencyWindows(t *testing.T) {
	for _, max := range []int{1, 2, 3} {
		var ran atomic.Int32
		request := 0
		cfg := lune.Config{Limits: lune.Limits{MaxParallel: max},
			Model: lune.ModelFunc(func(_ context.Context, r lune.Request) (lune.Turn, error) {
				request++
				if request == 1 {
					return lune.Turn{Calls: []lune.Call{{ID: "a", Name: "foo"}, {ID: "b", Name: "foo"}, {ID: "c", Name: "foo"}}}, nil
				}
				return lune.Turn{Text: "ok"}, nil
			}),
			Authorize: func(ctx context.Context, d lune.Definition, c lune.Call) (context.Context, error) {
				if c.ID == "a" {
					return nil, lune.ErrPermissionDenied
				}
				return ctx, nil
			},
			Tools: []lune.Tool{{Definition: lune.Definition{Name: "foo", Parallel: true}, Run: lune.TextTool(func(ctx context.Context, _ string) (string, error) { ran.Add(1); return "ok", nil })}}}
		s, err := lune.NewSession(cfg)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Run(t.Context(), "sample")
		if err != nil {
			t.Fatal(err)
		}
		if ran.Load() != 0 {
			t.Errorf("MaxParallel=%d: %d unstarted sibling calls ran after denial", max, ran.Load())
		}
	}
}
