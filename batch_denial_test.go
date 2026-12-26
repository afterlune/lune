package lune_test

import (
	"context"
	"errors"
	"strings"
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

type failAfterDeniedReceipt struct{ failNextWrite }

func (s *failAfterDeniedReceipt) SaveCheckpoint(ctx context.Context, rec lune.Record, reply *lune.ResumeInput) error {
	if err := s.failNextWrite.SaveCheckpoint(ctx, rec, reply); err != nil {
		return err
	}
	cp, err := lune.DecodeCheckpoint[lune.Conversation](rec.RunID, rec)
	if err == nil && cp.State.Receipts["a"].Denied {
		s.fail.Store(true)
	}
	return nil
}

func TestToolDenialSurvivesCrashBeforeObservation(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	cfg := lune.Config{Store: &failAfterDeniedReceipt{},
		Model: lune.ModelFunc(func(_ context.Context, r lune.Request) (lune.Turn, error) {
			if len(r.Context) == 1 {
				return lune.Turn{Calls: []lune.Call{{ID: "a", Name: "tool"}, {ID: "b", Name: "tool"}}}, nil
			}
			if len(r.Context) != 3 || r.Context[1].Output.Display() != "Error: permission denied." || !strings.Contains(r.Context[2].Output.Display(), "Skipped") {
				t.Error("wrong recovery result")
			}
			return lune.Turn{Text: "ok"}, nil
		}),
		Authorize: func(c context.Context, _ lune.Definition, _ lune.Call) (context.Context, error) { return c, nil },
		Tools: []lune.Tool{{Definition: lune.Definition{Name: "tool"}, Run: func(context.Context, string) (lune.Content, error) {
			calls.Add(1)
			return nil, errors.Join(lune.ErrPermissionDenied, errors.New("private detail"))
		}}},
	}
	s, err := lune.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Run(ctx, "start"); !errors.Is(err, errWriteRejected) {
		t.Fatal(err)
	}
	id := s.ID()
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := lune.OpenSession(ctx, id, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	result, err := continueSession(ctx, reopened, nil)
	if err != nil || result.Answer != "ok" || calls.Load() != 1 {
		t.Fatal(result.Status, err, calls.Load())
	}
}
