package modelruntime

import "github.com/afterlune/lune/app/internal/host/model"

// EstimateInputItemTokens estimates one input item on its own. Callers that
// price many items (compaction planning) use it to avoid re-estimating the whole
// request for every candidate change.
func EstimateInputItemTokens(item model.InputItem) int64 {
	estimate := tokenEstimator{}
	estimate.addInputItem(normalizedEstimateItem(item))
	return estimate.value()
}
