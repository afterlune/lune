package workbench

import (
	"context"
	"errors"
	"testing"

	"github.com/afterlune/lune/desktop/internal/client"
)

type savedSelection struct {
	session client.Session
	calls   int
}

func (s *savedSelection) Call(_ context.Context, method string, params, out any) error {
	s.calls++
	if method != "session.get" || params.(client.Params)["sessionId"] != s.session.ID {
		return errors.New("unexpected lookup")
	}
	*out.(*client.Session) = s.session
	return nil
}

func TestRestoreSelectionBeyondFirstPage(t *testing.T) {
	last := &savedSelection{session: client.Session{ID: "old"}}
	first := []client.Session{{ID: "recent"}}
	current, items := restoreSelection(t.Context(), last, first, "old")
	if current != "old" || len(items) != 2 || items[0].ID != "old" || last.calls != 1 {
		t.Fatalf("did not restore %q", current)
	}
	current, items = restoreSelection(t.Context(), last, first, "recent")
	if current != "recent" || len(items) != 1 || last.calls != 1 {
		t.Fatal("unnecessary lookup")
	}
	last.session.Archived = true
	current, _ = restoreSelection(t.Context(), last, first, "old")
	if current != "recent" {
		t.Fatal("archived session was restored")
	}
	current, _ = restoreSelection(t.Context(), last, first, "deleted")
	if current != "recent" {
		t.Fatal("unavailable session took over")
	}
}
