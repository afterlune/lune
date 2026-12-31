package modeltransport

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestStreamProgressDeadline(t *testing.T) {
	for _, mode := range []string{"stall", "idle", "progress", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				_, err := WatchStream(ctx, func(ctx context.Context, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
					if mode == "cancel" {
						cancel()
					}
					if mode == "progress" || mode == "idle" {
						for range 5 {
							time.Sleep(time.Minute)
							if err := emit(model.ModelStreamEvent{Type: model.ModelStreamTextDelta, Delta: "a"}); err != nil {
								return nil, err
							}
						}
						if mode == "progress" {
							return &model.ModelResponse{Status: "completed"}, ctx.Err()
						}
					}
					<-ctx.Done()
					return nil, ctx.Err()
				}, func(model.ModelStreamEvent) error { return nil })
				if mode == "progress" {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				if mode == "cancel" {
					if !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
					return
				}
				want := 2 * time.Minute
				if mode == "idle" {
					want = 8 * time.Minute
				}
				if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != want {
					t.Fatalf("elapsed=%v error=%v", time.Since(start), err)
				}
			})
		})
	}
}
