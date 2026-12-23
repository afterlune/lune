package rewind

import (
	"encoding/json"
	"testing"
)

func TestRewindIndexIncludesAttachmentOnlyTurns(t *testing.T) {
	h, err := Read(json.RawMessage(`[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"img"}]},{"type":"message","role":"assistant","content":"ignore"},{"type":"message","role":"user","content":"@file\n\n---\n[Attached File Context: file]\n\u0060\u0060\u0060go\ndata\n\u0060\u0060\u0060"}]`))
	if err != nil || len(h.Turns) != 2 || !h.Turns[0].Attachments || h.Turns[1].Text != "@file" || !h.Turns[1].Attachments {
		t.Fatal(h, err)
	}
	for _, args := range [][]string{{"0"}, {"to"}, {"to", "-1"}, {"2", "3"}} {
		if _, err := Parse(args); err == nil {
			t.Error(args)
		}
	}
	cmd, err := Parse([]string{"to", "2"})
	if err != nil {
		t.Fatal(err)
	}
	if index, err := cmd.Index(5); index != 1 || err != nil {
		t.Fatal(index, err)
	}
	if _, err := cmd.Index(1); err == nil {
		t.Fatal("accepted invalid absolute index")
	}
}
