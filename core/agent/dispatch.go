package agent

import "context"

type Outcome[T any] struct {
	Output T
	Err    error
}

// Dispatch runs the eligible prefix, stopping at the first exclusive call or
// observed error. Already admitted calls are joined, including on cancellation.
// Results are in submission order, even when a later sibling finishes first.
func Dispatch[T any](ctx context.Context, count, limit int, eligible func(int) bool, run func(int) (T, error)) []Outcome[T] {
	if limit <= 0 || count <= 0 {
		return nil
	}
	limit = min(limit, count)
	results := make([]Outcome[T], count)
	done := make(chan int, limit)
	started, active := 0, 0
	stopped := false
	defer func() {
		for active > 0 {
			<-done
			active--
		}
	}()
	for {
		for !stopped && active < limit && started < count && ctx.Err() == nil {
			if !eligible(started) {
				stopped = true
				break
			}
			i := started
			started++
			active++
			go func() {
				defer func() { done <- i }()
				defer CatchPanic("tool", &results[i].Err)
				results[i].Output, results[i].Err = run(i)
			}()
		}
		if active == 0 {
			return results[:started]
		}
		i := <-done
		active--
		if results[i].Err != nil {
			stopped = true
		}
	}
}
