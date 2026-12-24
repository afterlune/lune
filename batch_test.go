package lune_test

import (
	"slices"
	"testing"

	"github.com/afterlune/lune"
)

func TestBatchProgress(t *testing.T) {
	b := lune.Batch[string]{PendingCalls: []string{"a", "b", "c", "d"}}
	ready := map[int]bool{0: true, 2: true}
	var results []string
	commit := func(i int, c string) bool {
		if !ready[i] {
			return false
		}
		results = append(results, c)
		return true
	}
	b.Drain(commit)
	if b.PendingIndex != 1 || !slices.Equal(results, []string{"a"}) {
		t.Fatal("consumed past a gap")
	}
	for i, c := range b.Unstarted(func(i int, _ string) bool { return ready[i] }) {
		if c != "b" && c != "d" {
			t.Fatal("replaced a completed result")
		}
		ready[i] = true
	}
	b.Drain(commit)
	if !slices.Equal(results, b.PendingCalls) || b.PendingIndex != 4 {
		t.Fatal("wrong result order", results)
	}
	for _, i := range []int{-1, 5} {
		b.PendingIndex = i
		if b.Validate() == nil {
			t.Fatal("accepted invalid progress", i)
		}
	}
}
