package core

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestIndependentInboxAdmissionAndCancellation(t *testing.T) {
	var m inboxes
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	leave, err := m.enter(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	other, err := m.enter(ctx, "b")
	if err != nil {
		t.Fatal("another session was blocked", err)
	}
	other()
	waiting, stop := context.WithTimeout(ctx, 10*time.Millisecond)
	defer stop()
	if _, err = m.enter(waiting, "a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("same session was not serialized: %v", err)
	}
	leave()
	leave, err = m.enter(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	leave()
	if len(m.active) != 0 {
		t.Fatal("inbox retained after last release")
	}
}
