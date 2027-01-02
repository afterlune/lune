package workbench

import (
	"bytes"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/egoist/mygo/ui"
)

func TestExplicitWorkspaceConnectsDuringFirstLayout(t *testing.T) {
	dir := t.TempDir()
	w := New(platform.Bundle{}, "test", dir)
	defer w.Close()
	initial := ""
	tt := ui.NewTester(func() {
		w.View()
		initial = w.dir.Peek()
	}, 1040, 700)
	defer tt.Close()
	if initial != dir || w.link == nil {
		t.Fatal("first layout mounted the home screen")
	}
}

func TestInspectorMountsOnFirstUseAndSurvivesHide(t *testing.T) {
	for _, saved := range []bool{false, true} {
		w := New(platform.Bundle{}, "test", "")
		defer w.Close()
		w.dir.Set(t.TempDir())
		if saved {
			var dock dockLayout
			dock.place("changes", 0, "")
			w.studio.dock.Set(dock)
		}
		tt := ui.NewTester(w.View, 1140, 760)
		defer tt.Close()
		tt.Frame()
		if w.studio.paneViews[0].Valid() {
			t.Fatal("hidden tool pane mounted at startup")
		}
		w.activateTab("changes")
		tt.Frame()
		pane := w.studio.paneViews[0]
		if !pane.Valid() {
			t.Fatal("tool pane missing on first use")
		}
		w.panel.Set("")
		tt.Frame()
		w.panel.Set("changes")
		tt.Frame()
		if !pane.Valid() || w.studio.paneViews[0] != pane {
			t.Fatal("hiding the pane destroyed the mounted controls")
		}
	}
}

func TestComposerEstimateTracksOnlyCurrentContext(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	w.dir.Set(t.TempDir())
	w.ready.Set(true)
	tt := ui.NewTester(w.View, 1140, 760)
	defer tt.Close()
	tt.Frame()
	field := w.composerInput
	check := func(text string, images int) {
		t.Helper()
		tt.Frame()
		want := fmt.Sprintf("≈ %d tokens", local.DraftEstimator("", images)(text))
		if field != w.composerInput || !strings.Contains(strings.Join(tt.Texts(), "\n"), want) {
			t.Fatalf("missing %q or replaced the composer", want)
		}
	}
	w.refs.Set([]reference{{Title: "摘录", Text: "first\nsecond"}})
	check("> 摘录\n> first\n> second", 0)
	w.input.Set("中文")
	check("中文\n\n> 摘录\n> first\n> second", 0)
	w.files.Set([]attachment{{Name: "a.txt", MediaType: "text/plain", Data: []byte("内容")}})
	check("中文\n\n> 摘录\n> first\n> seconda.txt内容", 0)
	w.refs.Set(nil)
	check("中文a.txt内容", 0)
	w.files.Set([]attachment{{Name: "b.txt", MediaType: "text/plain", Data: []byte("updated text")}})
	check("中文b.txtupdated text", 0)
	w.files.Set(nil)
	tt.Frame()
	if strings.Contains(strings.Join(tt.Texts(), "\n"), "≈ ") {
		t.Fatal("retained estimate after context was removed")
	}
}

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
	field := w.composerInput
	tt.Compose("pin", 3)
	draft.text.Set("**说明**\n\n```go\nfunc main(){}\n```")
	tt.Advance(time.Millisecond * 20)
	if w.input.Peek() != "" {
		t.Fatal("composition committed early")
	}
	tt.Compose("", 0)
	tt.Type("拼音输入")
	if w.input.Peek() != "拼音输入" || w.composerInput != field {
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

func TestWorkspaceComposerAndToolDisclosure(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	tt := ui.NewTester(w.View, 1320, 820)
	defer tt.Close()
	tt.Frame()
	if _, ok := tt.Find("Open workspace"); !ok {
		t.Fatal("missing workspace picker")
	}
	if _, ok := tt.Find("Message"); ok {
		t.Fatal("composer mounted before choosing a workspace")
	}

	w.dir.Set(t.TempDir())
	w.ready.Set(true)
	tt.Advance(300 * time.Millisecond)
	tt.Key(ui.Cmd|ui.Shift, ui.KeyM)
	tt.Type("检查改动")
	if w.input.Peek() != "检查改动" {
		t.Fatal("focus shortcut did not route text to the composer")
	}
	before, ok := tt.Find("Message")
	if !ok || before.Y > 550 {
		t.Fatal("new conversation composer out of reach", before)
	}

	w.selected.Set("one")
	w.rows.Set([]*message{{role: "tools", key: "batch", tools: []*toolCall{
		{name: "command", outcome: "failed", output: "command output"},
		{name: "read_file", outcome: "succeeded", output: "file content"},
	}}})
	tt.Advance(250 * time.Millisecond)
	after, ok := tt.Find("Message")
	if !ok || after.Y <= before.Y || w.input.Peek() != "检查改动" {
		t.Fatal("changing layout lost the draft or did not dock the composer", after)
	}
	for i := 0; i < 4; i++ {
		if _, ok := tt.Find("failed"); !ok {
			t.Fatal("failure status hidden")
		}
		if err := tt.Click("2 tool calls"); err != nil {
			t.Fatal(err)
		}
		tt.Advance(180 * time.Millisecond)
		for _, output := range []string{"command output", "file content"} {
			if _, ok := tt.Find(output); ok != (i%2 == 0) {
				t.Fatalf("incorrect disclosure at step %d for %s", i, output)
			}
		}
	}
	w.desktop.quick.Set(true)
	tt.Resize(440, 440)
	tt.SetDark(true)
	tt.Advance(300 * time.Millisecond)
	for _, label := range []string{"Send", "Message", "Model and permissions"} {
		b, ok := tt.Find(label)
		if !ok || b.X < 0 || b.X+b.W > 440 || b.Y+b.H > 440 || b.W <= 0 {
			t.Fatalf("%q out of bounds %v", label, b)
		}
	}
}

// Reference rectangles in DIPs from the 1320 x 820 desktop renderer.
func TestDesktopReferenceLayout(t *testing.T) {
	for _, scale := range []float32{1, 1.25, 1.5, 1.75, 2} {
		t.Run(fmt.Sprint(scale), func(t *testing.T) {
			w := New(platform.Bundle{}, "test", "")
			defer w.Close()
			tt := ui.NewTesterWith(w.View, 1320, 820, ui.TesterOptions{ReduceMotion: true})
			defer tt.Close()
			tt.SetScale(scale)
			check := func(label string, x, y, width, height float32) {
				t.Helper()
				r, ok := tt.Find(label)
				close := func(a, b float32) bool { return a-b <= 2 && b-a <= 2 }
				if !ok || !close(r.X, x) || !close(r.Y, y) || !close(r.W, width) || !close(r.H, height) {
					t.Fatalf("%s at %v, want %.1f %.1f %.1f %.1f", label, r, x, y, width, height)
				}
			}
			tt.Frame()
			if runtime.GOOS == "windows" {
				check("Workspace path", 584, 422, 387, 36)
			}
			if err := tt.Click("Remote Core"); err != nil {
				t.Fatal(err)
			}
			tt.Frame()
			if _, ok := tt.Find("Access token"); !ok {
				t.Fatal("remote connection fields not mounted")
			}
			if err := tt.Click("This computer"); err != nil {
				t.Fatal(err)
			}
			tt.Frame()
			if _, ok := tt.Find("Access token"); ok {
				t.Fatal("remote secret field survived switching tabs")
			}
			w.dir.Set("lune")
			w.ready.Set(true)
			tt.Advance(300 * time.Millisecond)
			check("New conversation", 10, 52, 260, 38)
			if runtime.GOOS == "windows" {
				check("Message", 459, 381, 684, 48)
			}
			if err := tt.Click("Understand a project"); err != nil {
				t.Fatal(err)
			}
			if w.input.Peek() != "Help me understand this project." || w.sending.Peek() {
				t.Fatal("suggestion must populate the draft only")
			}
			w.rows.Set([]*message{{key: "u", role: "user", text: ui.NewSignal("Hello"), done: ui.NewSignal(true)}})
			tt.Advance(300 * time.Millisecond)
			check("Message", 459, 682, 684, 48)
			check("Send", 1111, 740, 32, 32)
			for _, dark := range []bool{false, true} {
				tt.SetDark(dark)
				tt.Advance(300 * time.Millisecond)
				img := tt.Image()
				color := func(x, y int, want uint32) {
					t.Helper()
					p := img.RGBAAt(int(float32(x)*scale), int(float32(y)*scale))
					if got := uint32(p.R)<<16 | uint32(p.G)<<8 | uint32(p.B); got != want {
						t.Fatalf("at %d,%d got #%06x want #%06x", x, y, got, want)
					}
				}
				if dark {
					color(305, 400, 0x151517)
					color(50, 400, 0x1b1b1c)
				} else {
					color(305, 400, 0xffffff)
					color(50, 400, 0xf8f9fa)
				}
			}
			w.toggleSidebar()
			tt.Advance(300 * time.Millisecond)
			check("Message", 282, 682, 813, 48)
		})
	}
}

func TestSettingsSections(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	tt := ui.NewTester(w.View, 1320, 820)
	defer tt.Close()
	d := editorFor(w, "", client.Config{})
	d.open()
	tt.Advance(300 * time.Millisecond)
	for _, section := range []string{"MCP", "Runtime & Agents", "Workspace & permissions", "Terminal", "Advanced", "Remote & Token", "General", "Models"} {
		if err := tt.Click(section); err != nil {
			t.Fatal(err)
		}
		tt.Advance(300 * time.Millisecond)
		if page := w.dialog.Peek(); page == nil || page.title != section || page.settings != d {
			t.Fatalf("lost settings draft on %s", section)
		}
	}
}

func TestAmbientPlaysOnlyOnVisibleMotionEnabledSurfaces(t *testing.T) {
	for _, reduced := range []bool{false, true} {
		func() {
			w := New(platform.Bundle{}, "test", "")
			defer w.Close()
			tt := ui.NewTesterWith(w.ambient, 720, 440, ui.TesterOptions{ReduceMotion: reduced})
			defer tt.Close()
			tt.Frame()
			start := tt.Image().Pix
			tt.Advance(370 * time.Millisecond)
			tt.Advance(1750 * time.Millisecond)
			code := tt.Image().Pix
			if bytes.Equal(start, code) != reduced {
				t.Fatal("incorrect initial animation state", reduced)
			}
			tt.Advance(tideDuration)
			if !bytes.Equal(start, tt.Image().Pix) {
				t.Fatal("ambient frame not cleared at rest")
			}
			tt.ClickAt(ui.Point{X: 100, Y: 120})
			tt.Advance(1750 * time.Millisecond)
			dots := tt.Image().Pix
			if bytes.Equal(start, dots) != reduced || bytes.Equal(code, dots) != reduced {
				t.Fatal("click did not alternate animation", reduced)
			}
			w.desktop.hidden.Set(true)
			tt.Advance(time.Second)
			if !bytes.Equal(start, tt.Image().Pix) {
				t.Fatal("hidden window still drawing ambient frames")
			}
		}()
	}
}

func TestTurnDirectoryAndCodeBlock(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	w.dir.Set(t.TempDir())
	w.selected.Set("conversation")
	w.rows.Set([]*message{
		{key: "first", role: "user", text: ui.NewSignal("first turn"), done: ui.NewSignal(true)},
		{key: "second", role: "user", text: ui.NewSignal("second turn"), done: ui.NewSignal(true)},
		{key: "code", role: "assistant", text: ui.NewSignal("```go\nfunc main(){}\n```"), done: ui.NewSignal(true)},
	})
	tt := ui.NewTester(w.View, 1080, 790)
	defer tt.Close()
	tt.Advance(time.Second)
	for _, name := range []string{"▾ Collapse code", "▸ Expand code", "Jump to turn"} {
		if err := tt.Click(name); err != nil {
			t.Fatal(err)
		}
		tt.Advance(400 * time.Millisecond)
	}
	if err := tt.Focus("Search turns"); err != nil {
		t.Fatal(err)
	}
	tt.Type("second")
	tt.Frame()
	if err := tt.Click("second turn"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(400 * time.Millisecond)
	if w.reading.match.Peek() != "second" || w.dialog.Peek() != nil {
		t.Fatal("turn jump")
	}
}
