package lune

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"slices"
	"strings"
	"unicode/utf8"
)

// Content preserves the order of text and binary parts in one message.
type Content []Part
type Part struct {
	Text  string `json:",omitempty"`
	Media *Media `json:",omitempty"`
}
type Media struct {
	MIME string
	Data []byte
}

// ErrUnsupportedMedia indicates that a text-only adapter cannot represent the input.
var ErrUnsupportedMedia = errors.New("unsupported media")

func Text(text string) Part           { return Part{Text: text} }
func TextContent(text string) Content { return Content{Text(text)} }
func Binary(mimeType string, data []byte) Part {
	return Part{Media: &Media{MIME: mimeType, Data: slices.Clone(data)}}
}

func (c Content) Clone() Content {
	out := slices.Clone(c)
	for i, p := range c {
		if m := p.Media; m != nil {
			out[i].Media = &Media{MIME: m.MIME, Data: slices.Clone(m.Data)}
		}
	}
	return out
}

func (c Content) Validate() error {
	for _, p := range c {
		if !utf8.ValidString(p.Text) {
			return errors.New("invalid UTF-8 content")
		}
		if m := p.Media; m != nil {
			typ, _, err := mime.ParseMediaType(m.MIME)
			if err != nil || typ != m.MIME || !strings.Contains(typ, "/") || strings.Contains(typ, "*") || len(m.Data) == 0 || p.Text != "" {
				return errors.New("expected nonempty binary data with a canonical MIME type or a text part")
			}
		}
	}
	return nil
}

func (c Content) MediaBytes() int {
	n := 0
	for _, p := range c {
		if p.Media != nil {
			n += len(p.Media.Data)
		}
	}
	return n
}

func (c Content) Equal(other Content) bool {
	return slices.EqualFunc(c, other, func(a, b Part) bool {
		if a.Text != b.Text {
			return false
		}
		if a.Media == nil || b.Media == nil {
			return a.Media == b.Media
		}
		return a.Media.MIME == b.Media.MIME && bytes.Equal(a.Media.Data, b.Media.Data)
	})
}

// Display formats a human-readable summary without embedding binary payloads.
func (c Content) Display() string {
	var b strings.Builder
	for _, p := range c {
		if m := p.Media; m != nil {
			fmt.Fprintf(&b, "[%s, %d bytes]", m.MIME, len(m.Data))
		} else {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func (c Content) PlainText() (string, error) {
	for _, p := range c {
		if p.Media != nil {
			return "", fmt.Errorf("%w: expected text, got %s", ErrUnsupportedMedia, p.Media.MIME)
		}
	}
	return c.Display(), nil
}

// TextTool lifts a text-only function into a Tool.Run callback.
func TextTool(fn func(context.Context, string) (string, error)) func(context.Context, string) (Content, error) {
	return func(ctx context.Context, input string) (Content, error) {
		text, err := fn(ctx, input)
		return TextContent(text), err
	}
}

func (e Entry) clone() Entry {
	if e.Reply != nil {
		copy := *e.Reply
		copy.Continuation = slices.Clone(copy.Continuation)
		e.Reply = &copy
	}
	e.User = e.User.Clone()
	e.Output = e.Output.Clone()
	return e
}
