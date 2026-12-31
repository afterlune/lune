package core

import (
	"encoding/json"
	"errors"
	"reflect"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// CheckSession validates a single committed snapshot. It never claims work,
// contacts a provider, publishes events or submits continuations.
func CheckSession(snapshot storage.RecoverySnapshot) error {
	if snapshot.DataVersion != CurrentSessionDataVersion {
		return errors.New("unsupported session data version")
	}
	return verifyExecutionProjection(snapshot)
}

func verifyExecutionProjection(snapshot storage.RecoverySnapshot) error {
	data, err := checkedUsage(snapshot)
	if err != nil {
		return err
	}
	if data != nil {
		return errors.New("request log disagrees with usage projection")
	}
	return nil
}

// RebuildUsage is a transaction callback for an explicitly authorized repair.
// It refuses to change anything if the source records cannot be reconciled.
func RebuildUsage(snapshot storage.RecoverySnapshot) (json.RawMessage, error) {
	if snapshot.DataVersion != CurrentSessionDataVersion {
		return nil, errors.New("unsupported session data version")
	}
	return checkedUsage(snapshot)
}

func checkedUsage(snapshot storage.RecoverySnapshot) (json.RawMessage, error) {
	if err := verifyReceipts(snapshot); err != nil {
		return nil, err
	}
	if len(snapshot.Usage) != len(snapshot.UsageKeys) {
		return nil, errors.New("incomplete usage journal")
	}
	view, err := replayRequests(snapshot.Usage, snapshot.UsageKeys)
	if err != nil {
		return nil, err
	}
	// Failed requests can leave fully charged, unsettled reservations.
	// Only a confirmed unsent attempt can settle without measured usage.
	for id, count := range snapshot.Reservations {
		n, measured := 0, 0
		var tokens int64
		for i, k := range snapshot.UsageKeys {
			if k.ExecutionID != id {
				continue
			}
			n++
			var r UsageRecord
			if err := json.Unmarshal(snapshot.Usage[i], &r); err != nil {
				return nil, err
			}
			if r.Unsent && (!r.Failed || r.Usage.TotalTokens != 0) {
				return nil, errors.New("invalid unsent usage record")
			}
			if r.Usage.TotalTokens > 0 || r.Unsent {
				measured++
				tokens += r.Usage.TotalTokens
			}
		}
		if n > count.Reserved || measured < count.Settled || tokens < count.Tokens || count.Settled == measured && tokens != count.Tokens {
			return nil, errors.New("request log disagrees with token reservations")
		}
	}
	var current usageView
	err = json.Unmarshal(snapshot.Projection, &current)
	if len(current.AgentUsage) == 0 {
		current.AgentUsage = nil
	}
	if err == nil && reflect.DeepEqual(current, view) {
		return nil, nil
	}
	return json.Marshal(view)
}
