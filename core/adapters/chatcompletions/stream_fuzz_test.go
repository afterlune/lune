package chatcompletions

import (
	"context"
	"strings"
	"testing"
)

// FuzzChatCompletionsStream probes the Chat Completions SSE stream decoder with
// arbitrary framing, split JSON, and truncated chunks to guarantee it never panics.
func FuzzChatCompletionsStream(f *testing.F) {
	for _, seed := range []string{
		"data: [DONE]\n\n",
		"data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n",
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"fn\",\"arguments\":\"{}\"}}]}}],\"finish_reason\":\"stop\"}\n\n",
		"data: {\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2,\"total_tokens\":3}}\n\n",
		"data: {\"error\":{\"message\":\"bad request\",\"code\":\"400\"}}\n\n",
		"data: {broken json\n\n",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, payload string) {
		_, _ = readChatStream(context.Background(), strings.NewReader(payload), nil, "fuzz-model")
	})
}
