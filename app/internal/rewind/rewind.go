// Package rewind indexes the canonical transcript by user turn for terminal clients.
package rewind

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/terminaltext"
)

type Turn struct {
	Text        string
	Attachments bool
}

func (t Turn) Label() string {
	s := strings.Join(strings.Fields(terminaltext.Sanitize(t.Text)), " ")
	if t.Attachments {
		s = "[attachment] " + s
	}
	if s == "" {
		return "(empty message)"
	}
	r := []rune(s)
	if len(r) > 80 {
		return string(r[:80]) + "…"
	}
	return s
}

type History struct {
	Turns  []Turn
	Digest string
}

func Read(raw json.RawMessage) (History, error) {
	var input model.ResponseInput
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &input); err != nil {
			return History{}, fmt.Errorf("decode history: %w", err)
		}
	}
	h := History{Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
	if input.Text != nil {
		input.Items = []model.InputItem{model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(*input.Text)}}
	}
	for _, item := range input.Items {
		msg, ok := item.(model.InputMessage)
		if !ok || msg.Role != model.RoleUser {
			continue
		}
		var turn Turn
		if msg.Content.Text != nil {
			turn.Text = *msg.Content.Text
		}
		for _, part := range msg.Content.Parts {
			switch v := part.(type) {
			case model.InputText:
				turn.Text += v.Text
			case model.OutputText:
				turn.Text += v.Text
			default:
				turn.Attachments = true
			}
		}
		// File mentions are re-expanded from the workspace when the draft is sent.
		if prompt, tail, ok := strings.Cut(turn.Text, "\n\n---\n[Attached File Context: "); ok && strings.Contains(prompt, "@") && strings.Contains(tail, "]\n```") && strings.HasSuffix(strings.TrimSpace(tail), "\n```") {
			turn.Text, turn.Attachments = prompt, true
		}
		h.Turns = append(h.Turns, turn)
	}
	return h, nil
}

type Command struct {
	List, Preview, Absolute bool
	N                       int
}

const Usage = "/rewind [N | to N | preview [N]]"

func Parse(args []string) (Command, error) {
	if len(args) == 0 {
		return Command{List: true}, nil
	}
	var cmd Command
	switch strings.ToLower(args[0]) {
	case "preview", "-p", "--preview":
		cmd.Preview = true
		args = args[1:]
		if len(args) == 0 {
			cmd.N = 1
			return cmd, nil
		}
	case "to":
		cmd.Absolute = true
		args = args[1:]
	}
	if len(args) == 1 {
		if n, err := strconv.Atoi(args[0]); err == nil && n > 0 {
			cmd.N = n
			return cmd, nil
		}
	}
	return Command{}, fmt.Errorf("usage: %s", Usage)
}

// Index returns the zero-based first turn to remove.
func (c Command) Index(total int) (int, error) {
	if c.Absolute {
		if c.N > total {
			return 0, fmt.Errorf("turn %d not found (1–%d)", c.N, total)
		}
		return c.N - 1, nil
	}
	return max(0, total-c.N), nil
}

// Preview binds the next explicit rewind to the history the user inspected.
type Preview struct{ session, digest string }

func (p *Preview) Check(id string, h History, cmd Command) error {
	if cmd.Preview || cmd.List {
		*p = Preview{id, h.Digest}
		return nil
	}
	if p.session == id && p.digest != h.Digest {
		return fmt.Errorf("session history changed; preview the rewind again")
	}
	return nil
}
