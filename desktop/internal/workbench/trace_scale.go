package workbench

import (
	"cmp"
	"math"
	"slices"
)

type traceScale int

const (
	wallTime traceScale = iota
	activeTime
	equalWidth
)

func (scale traceScale) label() string {
	switch scale {
	case activeTime:
		return tr("Hide idle gaps")
	case equalWidth:
		return tr("Equal width")
	default:
		return tr("Time scale")
	}
}

type traceBar struct{ offset, width, span int64 }

// Only measured intervals contribute to active time. Two concurrent tools
// share the overlapping portion of the axis, even across separate batches.
func (r turn) timeline(scale traceScale) ([]traceBar, int64) {
	bars := make([]traceBar, len(r.steps))
	start, end := r.start, r.end
	var timed []int
	for i, a := range r.steps {
		if a.at <= 0 || a.ms <= 0 || a.at > math.MaxInt64-a.ms {
			continue
		}
		if start <= 0 || a.at < start {
			start = a.at
		}
		end = max(end, a.at+a.ms)
		timed = append(timed, i)
	}
	slices.SortStableFunc(timed, func(i, j int) int { return cmp.Compare(r.steps[i].at, r.steps[j].at) })
	var active, coveredUntil int64
	for ordinal, i := range timed {
		a := r.steps[i]
		overlap := max(0, coveredUntil-a.at)
		offset := active - overlap
		active += max(0, a.ms-overlap)
		coveredUntil = max(coveredUntil, a.at+a.ms)
		switch scale {
		case activeTime:
			bars[i] = traceBar{offset: offset, width: a.ms}
		case equalWidth:
			bars[i] = traceBar{int64(ordinal), 1, int64(len(timed))}
		default:
			bars[i] = traceBar{a.at - start, a.ms, end - start}
		}
	}
	if scale == activeTime {
		for _, i := range timed {
			bars[i].span = active
		}
	}
	return bars, active
}
