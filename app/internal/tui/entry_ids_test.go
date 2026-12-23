package tui

import (
	"fmt"
	"testing"
)

func TestRapidSystemEntriesKeepUniqueIDs(t *testing.T) {
	m := newTUIModel(nil, nil, "session")
	seen := make(map[string]int, 200)
	for i := 0; i < 200; i++ {
		id := m.addSystemEntry(fmt.Sprintf("notice %d", i))
		if first, duplicate := seen[id]; duplicate {
			t.Fatalf("entry %d reuses id %q from entry %d", i, id, first)
		}
		seen[id] = i
	}
}

func TestSystemEntryCompletionUpdatesItsOwnRow(t *testing.T) {
	m := newTUIModel(nil, nil, "session")
	first := m.addSystemEntry("first pending")
	m.addSystemEntry("second pending")
	m.addSystemEntry("third pending")
	m.finishSystemEntry(first, "first done")
	if len(m.entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(m.entries))
	}
	if m.entries[0].Text != "first done" || m.entries[1].Text != "second pending" || m.entries[2].Text != "third pending" {
		t.Fatalf("entries = %q, %q, %q", m.entries[0].Text, m.entries[1].Text, m.entries[2].Text)
	}
}
