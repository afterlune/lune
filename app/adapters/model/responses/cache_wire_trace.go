package responses

import (
	"encoding/json"
	"net/http"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/cachewire"
)

// ObservePromptCacheRequest lets a host transport report the final Responses
// payload after applying its own wire transformations. Diagnostics are active
// only when the request context carries a loop model attempt.
func ObservePromptCacheRequest(request *http.Request, body map[string]json.RawMessage) {
	cachewire.ObserveRequest(request, body)
}

// ObservePromptCacheTransport records which transport sent the request and how
// many bytes it sent, without recording any payload content.
func ObservePromptCacheTransport(request *http.Request, transport string, continued bool, items, bytes int) {
	cachewire.ObserveTransport(request, transport, continued, items, bytes)
}

// ResponseReplayInput projects a reply into the same input representation
// used by this adapter when Core replays the response in its history.
func ResponseReplayInput(response *model.ModelResponse) (*model.ResponseInput, error) {
	items := make([]model.InputItem, 0, len(response.Output))
	for _, item := range response.Output {
		raw, err := json.Marshal(item)
		if err != nil {
			return nil, err
		}
		items = append(items, model.UnknownInputItem{Raw: raw})
	}
	return normalizeHistoryInput(model.NewResponseInputItems(items...), true), nil
}

// ObservePromptCachePayload reports the size of each request component.
func ObservePromptCachePayload(request *http.Request, inputBytes, toolsBytes, instructionsBytes int) {
	cachewire.ObservePayload(request, inputBytes, toolsBytes, instructionsBytes)
}
