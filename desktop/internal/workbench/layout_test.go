package workbench

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/egoist/mygo/ui"
)

func TestConversationVirtualizesAndKeepsComposition(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	w.dir.Set(t.TempDir())
	rows := make([]*message, 10_000)
	for i := range rows {
		id := fmt.Sprintf("msg-%05d", i)
		rows[i] = &message{key: id, role: "assistant", offset: i, text: ui.NewSignal(id), done: ui.NewSignal(true)}
	}
	draft := rows[len(rows)-1]
	draft.done.Set(false)
	w.rows.Set(rows)
	tt := ui.NewTester(w.View, 1140, 760)
	defer tt.Close()
	tt.Advance(30 * time.Millisecond)
	if err := tt.Focus("Message"); err != nil {
		t.Fatal(err)
	}
	tt.Compose("pin", 3)
	draft.text.Set("**说明**\n\n```go\nfunc main(){}\n```")
	tt.Advance(time.Millisecond * 20)
	if w.input.Peek() != "" {
		t.Fatal("composition committed early")
	}
	tt.Compose("", 0)
	tt.Type("拼音输入")
	if w.input.Peek() != "拼音输入" {
		t.Errorf("lost input %q", w.input.Peek())
	}
	draft.text.Set("reply done")
	draft.done.Set(true)
	tt.SetDark(true)
	tt.Resize(800, 600)
	tt.Advance(time.Millisecond * 100)
	texts := tt.Texts()
	if len(texts) > 300 || strings.Contains(strings.Join(texts, "\n"), "msg-00000") {
		t.Fatalf("long history rendered outside viewport (%d nodes)", len(texts))
	}
	if !strings.Contains(strings.Join(texts, "\n"), "reply done") {
		t.Errorf("missing answer %q", texts)
	}
}

func TestDiffKeepsCoordinates(t *testing.T) {
	file := client.File{Path: "main.go", Lines: []client.DiffLine{
		{Kind: "context", OldLine: 3, NewLine: 3, Text: "a"},
		{Kind: "added", NewLine: 4, Text: "added"},
		{Kind: "context", OldLine: 4, NewLine: 5, Text: "b"},
		{Kind: "removed", OldLine: 12, Text: "removed"},
		{Kind: "context", OldLine: 13, NewLine: 13, Text: "c"},
	}}
	p, ok := patch(file)
	if !ok || len(p.Hunks) != 2 || p.Hunks[0].NewLines != 3 || p.Hunks[1].OldStart != 12 || p.Hunks[1].NewStart != 13 || p.Hunks[1].OldLines != 2 {
		t.Fatalf("bad hunks %#v", p)
	}
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	w.panel.Set("changes")
	w.changes.Set(&client.Changes{Files: []client.File{file}})
	tt := ui.NewTester(w.View, 1180, 800)
	defer tt.Close()
	if tt.Image() == nil {
		t.Fatal("empty diff")
	}
	if err := tt.Click("Hide panel"); err != nil || w.panel.Peek() != "" {
		t.Fatalf("hide inspector: %v", err)
	}
	file.Omitted = "mixed"
	if _, ok := patch(file); ok {
		t.Fatal("showed a patch for unverified lines")
	}
}
