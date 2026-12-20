package modeltransport

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// FuzzScanSSE probes the provider stream parser with arbitrary framing: split
// UTF-8, CRLF, missing blank lines, huge events, and truncated payloads. The
// parser must never panic and must propagate handler errors unchanged.
func FuzzScanSSE(f *testing.F) {
	for _, seed := range []string{
		"data: {}\n\n",
		"event: response.output_text.delta\ndata: {\"delta\":\"hi\"}\n\n",
		"data: [DONE]\n\n",
		"data: {\"a\":1}\r\n\r\n",
		"data: \n\n",
		"\n\n\n",
		"data: {\"x\":\"\xe4\xb8\xad\"}\n\n",
		"data:{\"x\":1}\n\n",
		"event: ping\n: comment\n\n",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, payload string) {
		events := 0
		err := ScanSSE(context.Background(), strings.NewReader(payload), func(event, data string) error {
			events++
			return nil
		})
		if err != nil && strings.Contains(err.Error(), "handler sentinel") {
			t.Fatalf("handler error was rewritten: %v", err)
		}

		sentinel := errors.New("handler sentinel")
		handlerErr := ScanSSE(context.Background(), strings.NewReader(payload), func(event, data string) error {
			return sentinel
		})
		if handlerErr != nil && !errors.Is(handlerErr, sentinel) {
			t.Fatalf("handler error lost: %v", handlerErr)
		}
	})
}
