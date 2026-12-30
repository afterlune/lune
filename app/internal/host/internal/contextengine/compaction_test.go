package contextengine

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestCompactionPolicy(t *testing.T) {
	request := model.ModelRequest{Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("old")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(strings.Repeat("detail ", 2000))},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("live")},
	)}
	both := model.CompactionSupport{InlineMinimum: 1000, Explicit: true}
	for _, tc := range []struct {
		name    string
		change  func(*Policy)
		backend string
		inline  bool
		head    int
	}{
		{"ordinary", func(*Policy) {}, "server", true, 0},
		{"manual", func(p *Policy) { p.Manual = true }, "server", false, 3},
		{"explicit", func(p *Policy) { p.Support.InlineMinimum = 0 }, "server", false, 2},
		{"initial pressure", func(p *Policy) { p.FirstRound = true }, "server", false, 2},
		{"overflow", func(p *Policy) { p.Overflow = true }, "local", false, 0},
		{"hard budget", func(p *Policy) { p.Usable = 100 }, "local", false, 0},
		{"custom", func(p *Policy) { p.Custom = true }, "custom", false, 0},
		{"no support", func(p *Policy) { p.Support = model.CompactionSupport{} }, "local", false, 0},
		{"manual inline only", func(p *Policy) { p.Support.Explicit = false; p.Manual = true }, "local", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := Policy{Support: both, Threshold: 3500, Usable: 30000, Before: 5000}
			tc.change(&policy)
			got := policy.Decide(request)
			if got.Backend != tc.backend || got.Inline != tc.inline || len(got.Head) != tc.head {
				t.Fatalf("got %q inline=%v head=%d", got.Backend, got.Inline, len(got.Head))
			}
			if got.Head != nil && len(got.Tail)+len(got.Head) != len(request.Input.Items) {
				t.Fatal("dropped context")
			}
		})
	}
}

func TestCheckpointProtocolIsolation(t *testing.T) {
	for _, ctx := range []model.ProviderContext{
		{Protocol: "other", Payload: json.RawMessage(`{"cursor":1}`)},
		{Protocol: "cursor", Payload: json.RawMessage("null")},
		{Protocol: "cursor"},
	} {
		if _, err := Replacement(model.ModelRequest{}, "cursor", &model.ModelResponse{ProviderContext: &ctx}); err == nil {
			t.Fatal("accepted invalid native context")
		}
	}
}
