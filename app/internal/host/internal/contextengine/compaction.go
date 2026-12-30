package contextengine

import (
	"bytes"
	"errors"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Decision separates when to compact from how a provider encodes the request.
// A nil Head means no explicit provider request. Tail is never submitted for
// an automatic checkpoint, so the active exchange remains in the next input.
type Decision struct {
	Backend    string
	Head, Tail []model.InputItem
	Turns      int
	Inline     bool
}

func UserTurns(input *model.ResponseInput) int {
	n := 0
	if input != nil {
		for _, item := range input.Items {
			if message, ok := item.(model.InputMessage); ok && message.Role == model.RoleUser {
				n++
			}
		}
	}
	return n
}

type Policy struct {
	Support                              model.CompactionSupport
	Custom, Manual, Overflow, FirstRound bool
	Usable, Threshold, Before, Overhead  int64
}

func (p Policy) Decide(request model.ModelRequest) Decision {
	local := Decision{Backend: "local"}
	if p.Custom {
		return Decision{Backend: "custom"}
	}
	if p.Overflow || !p.Support.Available() || request.Input == nil {
		return local
	}
	if p.Usable > 0 && p.Before > p.Usable {
		return local
	}
	if p.Manual {
		if p.Support.Explicit && (p.Usable <= 0 || p.Before < p.Usable) {
			return Decision{Backend: "server", Head: request.Input.Items, Turns: UserTurns(request.Input)}
		}
		return local
	}
	if p.Support.InlineMinimum > 0 && p.Threshold >= p.Support.InlineMinimum && !(p.FirstRound && p.Before >= p.Threshold) {
		return Decision{Backend: "server", Inline: true}
	}
	if !p.Support.Explicit || p.Before < p.Threshold || p.Usable <= 0 {
		return local
	}
	plan, err := PlanLocal(request, p.Usable, p.Before)
	if err != nil || len(plan.Head) == 0 || len(plan.Prefix) > 0 || plan.Turns == 0 {
		return local
	}
	head := request
	head.Input = model.NewResponseInputItems(plan.Head...)
	if modelruntime.EstimateInputTokens(head)+p.Overhead >= p.Usable {
		return local
	}
	return Decision{Backend: "server", Head: plan.Head, Tail: plan.Tail, Turns: plan.Turns}
}

// Replacement validates a provider's canonical window as a whole. Do not
// prune retained items before a checkpoint or expose them as new tool calls.
func Replacement(request model.ModelRequest, protocol string, response *model.ModelResponse) ([]model.InputItem, error) {
	if !response.Complete() || response.Error != nil {
		return nil, errors.New("incomplete provider compaction response")
	}
	if response.Model != "" && request.Model != "" && response.Model != request.Model {
		return nil, errors.New("checkpoint returned by a different model")
	}
	hasState := false
	if native := response.ProviderContext; native != nil {
		if protocol == "" || native.Protocol != protocol {
			return nil, errors.New("checkpoint returned by a different protocol")
		}
		if len(native.Payload) == 0 || bytes.Equal(bytes.TrimSpace(native.Payload), []byte("null")) {
			return nil, errors.New("empty checkpoint payload")
		}
		hasState = true
	}
	for _, it := range response.Output {
		if _, ok := it.(model.OutputCompaction); ok {
			hasState = true
		}
	}
	if !hasState {
		return nil, errors.New("provider compact response did not contain a compaction state item")
	}
	items, err := modelruntime.AppendResponseHistory(nil, response)
	if err != nil {
		return nil, err
	}
	if _, _, err := SummaryCuts(items, nil); err != nil {
		return nil, err
	}
	return items, nil
}
