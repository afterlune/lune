package workbench

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/egoist/mygo/ui"
)

func TestProjectionReplacesToolOutputAcrossBoundary(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	var v client.View
	if err := json.Unmarshal([]byte(`{"entries":[
  {"id":"m","item":{"type":"message","role":"user","content":"test"}},
  {"id":"a","item":{"type":"function_call","name":"command","call_id":"same","arguments":"{\"command\":\"go test\"}"}},
  {"id":"b","item":{"type":"function_call","name":"command","call_id":"same"}},
  {"id":"c","callEntryId":"b","item":{"type":"function_call_output","call_id":"same","output":"second"}},
  {"id":"d","callEntryId":"a","outcome":{"kind":"failure","exitCode":1},"item":{"type":"function_call_output","call_id":"same","output":"first"}}
 ]}`), &v); err != nil {
		t.Fatal(err)
	}
	w.receive(client.Update{View: &v})
	rows := w.rows.Peek()
	if len(rows) != 2 || len(rows[1].tools) != 2 || rows[1].tools[0].output != "first" || rows[1].tools[1].output != "second" || !strings.Contains(rows[1].tools[0].outcome, "exit 1") {
		t.Fatalf("wrong tool projection %+v", rows)
	}
	suffix := v
	suffix.ReplaceFrom = 4
	suffix.Entries = suffix.Entries[:4]
	w.receive(client.Update{View: &suffix})
	after := w.rows.Peek()
	if after[0] != rows[0] || after[1].tools[0].output != "" || after[1].tools[1].output != "second" || rows[1].tools[0].output != "first" {
		t.Fatal("stale output after rewind")
	}
}

func TestDraftGapAndCommit(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	v := &client.View{Draft: &client.Draft{ID: "a", ExecutionID: "exec", Text: "A", Sequence: 1}}
	v.State.Task.ExecutionID = "exec"
	w.receive(client.Update{View: v})
	var e client.Event
	if err := json.Unmarshal([]byte(`{"kind":"model_stream","executionId":"exec","stream":{"type":"text_delta","streamId":"a","sequence":2,"delta":"B"}}`), &e); err != nil {
		t.Fatal(err)
	}
	w.delta(e)
	w.delta(e)
	e.Stream.Sequence = 4
	w.delta(e)
	if text := w.stream.row.text.Peek(); text != "AB" {
		t.Fatal(text)
	}
	// The same stream can be in a snapshot behind a delivered delta, or
	// have an abbreviated live preview. Neither should discard local text.
	live := w.stream
	w.receive(client.Update{View: v})
	preview := *v
	preview.Draft = &client.Draft{ID: "a", ExecutionID: "exec", Text: "[Live preview truncated]", Sequence: 2}
	w.receive(client.Update{View: &preview})
	if w.stream != live || w.stream.row.text.Peek() != "AB" {
		t.Fatal("late draft replaced newer stream text")
	}
	repaired := preview
	repaired.Draft = &client.Draft{ID: "a", ExecutionID: "exec", Text: "ABCD", Sequence: 4}
	w.receive(client.Update{View: &repaired})
	if w.stream != live || w.stream.row.text.Peek() != "ABCD" {
		t.Fatal("snapshot did not repair a missing delta")
	}
	// A snapshot might already include the committed message while the
	// service is still clearing its live draft.
	final := repaired
	if err := json.Unmarshal([]byte(`{"entries":[{"id":"row","streamId":"a","item":{"type":"message","role":"assistant","content":"ABC"}}]}`), &final); err != nil {
		t.Fatal(err)
	}
	w.receive(client.Update{View: &final})
	if w.stream != nil {
		t.Fatal("draft survived committed answer")
	}
	e.Stream.Sequence = 1
	w.delta(e)
	if rows := w.rows.Peek(); len(rows) != 1 || rows[0].text.Peek() != "ABC" || !rows[0].done.Peek() {
		t.Fatalf("duplicated committed stream %v", rows)
	}
}

func TestAttachmentsRoundTripAndDraftIsolation(t *testing.T) {
	var imageData bytes.Buffer
	if err := png.Encode(&imageData, image.NewRGBA(image.Rect(0, 0, 3, 4))); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal([]map[string]string{
		{"text": "Caption"},
		{"text": "Attachment: \"x.md\"\ntext\n"},
		{"text": "Attachment: \"shot.png\""},
		{"type": "input_image", "image_url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(imageData.Bytes())},
	})
	msg, files := parts(raw, true)
	if msg != "Caption" || len(files) != 2 || files[1].Name != "shot.png" || !bytes.Equal(files[1].Data, imageData.Bytes()) || string(files[0].Data) != "text\n" {
		t.Fatal("attachment round trip")
	}
	if err := validate(files); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []attachment{{"../file.txt", "text/plain", nil}, {"x.md", "text/markdown", make([]byte, 1+128<<10)}, {"x.png", "image/png", []byte("not an image")}} {
		if bad.valid() == nil {
			t.Error(bad.Name)
		}
	}
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	w.scope = "A"
	w.restoreDraft()
	w.input.Set("New")
	w.files.Set(files)
	w.saveDraft()
	w.scope = "B"
	w.restoreDraft()
	if w.input.Peek() != "" || len(w.files.Peek()) != 0 {
		t.Fatal("draft leaked")
	}
	w.scope = "A"
	w.restoreDraft()
	if w.input.Peek() != "New" || !sameFiles(w.files.Peek(), files) {
		t.Fatal("lost draft")
	}
}

func TestAnswerHeldAtTopWhileMoreTextArrives(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	w.dir.Set("project")
	w.draftKey = "project/A"
	user := &message{key: "u", role: "user", text: ui.NewSignal("Question"), done: ui.NewSignal(true)}
	a := newAnswer(&client.Draft{ID: "answer", Text: "Short answer"})
	w.rows.Set([]*message{user, a.row})
	w.reading.answer(a.row.key)
	tt := ui.NewTester(w.View, 1040, 670)
	defer tt.Close()
	render := func() {
		for range 5 {
			tt.Advance(25 * time.Millisecond)
			tt.Frame()
		}
	}
	render()
	if !w.reading.list.AtEnd() {
		t.Fatal("initially not following")
	}
	a.row.text.Set(strings.Repeat("First line and the rest of the reply.\n\n", 60))
	render()
	top := func() float32 { return w.reading.mounted[a.row.key].Bounds().Y - w.reading.list.Bounds().Y }
	if y := top(); y < -2 || y > 2 || w.reading.list.AtEnd() {
		t.Fatalf("first row y=%.1f end=%v held=%v", y, w.reading.list.AtEnd(), w.reading.held)
	}
	a.row.text.Set(a.row.text.Peek() + strings.Repeat("Additional content.\n\n", 30))
	tt.Resize(860, 600)
	render()
	if y := top(); y < -2 || y > 2 {
		t.Fatalf("new output moved the answer to %.1f", y)
	}
	w.reading.list.ScrollBy(115)
	render()
	manual := top()
	if manual > -100 {
		t.Fatalf("manual scroll overridden: %.1f", manual)
	}
	a.row.text.Set(a.row.text.Peek() + "One more line")
	render()
	if d := top() - manual; d < -2 || d > 2 {
		t.Fatalf("manual position moved %.1f", d)
	}
	w.bookmark()
	if w.reading.saved["project/A"].key != a.row.key {
		t.Fatal("no session position")
	}
	w.reading.bottom()
	render()
	if !w.reading.list.AtEnd() {
		t.Fatal("jump did not follow end")
	}
	w.rows.Set(nil)
	w.reading.reset("project/B")
	render()
	w.reading.reset("project/A")
	w.rows.Set([]*message{user, a.row})
	render()
	if d := top() - manual; d < -2 || d > 2 {
		t.Fatalf("returning to a session changed the reading position by %.1f", d)
	}
}
