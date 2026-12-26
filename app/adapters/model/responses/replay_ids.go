package responses

import (
	"encoding/json"
	"strconv"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Responses sees a single array spanning multiple turns. The execution
// ledger only guarantees unique call IDs within a turn. Re-key later,
// complete pairs on the wire copy. Earlier input must remain byte stable
// as history grows, even when a later provider ID matches a generated ID.
func distinguishReplayPairs(items []model.InputItem) bool {
	open := map[string]int{}
	used := map[string]bool{}
	changed := false
	next := 0
	for i, item := range items {
		id, output := modelruntime.ToolBoundary(item)
		if id == "" {
			continue
		}
		start, pending := open[id]
		if !output {
			if pending {
				open[id] = -1
			} else {
				open[id] = i
			}
			continue
		}
		if !pending || start < 0 {
			continue
		}
		delete(open, id)
		if !used[id] {
			used[id] = true
			continue
		}
		alias := id
		for used[alias] {
			next++
			alias = "call_lune_" + strconv.Itoa(next)
		}
		call, ok := replayID(items[start], alias)
		if !ok {
			continue
		}
		out, ok := replayID(item, alias)
		if !ok {
			continue
		}
		items[start], items[i] = call, out
		used[alias] = true
		changed = true
	}
	return changed
}

// Preserve extra fields on provider-native items. No caller-owned struct
// or raw JSON buffer is mutated.
func replayID(item model.InputItem, id string) (model.InputItem, bool) {
	b, err := json.Marshal(item)
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(b, &fields) != nil || fields["call_id"] == nil {
		return nil, false
	}
	fields["call_id"], _ = json.Marshal(id)
	b, err = json.Marshal(fields)
	return model.UnknownInputItem{Raw: b}, err == nil
}
