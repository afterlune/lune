package contextengine

import "fmt"

func Ratio(r float64) float64 {
	if r <= 0 {
		return 0.8
	}
	return r
}

func Threshold(window, reserve int64, ratio float64, before int64, force bool) int64 {
	if force && window <= 0 {
		return max(1, before*3/4)
	}
	if window <= reserve {
		return 0
	}
	return max(1, int64(float64(window-reserve)*Ratio(ratio)))
}

func CheckBudget(model string, estimate, window, reserve int64) error {
	if window > 0 && estimate > window-reserve {
		return fmt.Errorf("estimated input %d tokens exceeds %s input budget %d; use /compact or choose a larger model", estimate, model, window-reserve)
	}
	return nil
}

// FitOutput keeps the adapter's existing default when the configured cap fits.
// Treat measured overhead as an estimate only. An overestimate must never
// reduce an otherwise admissible request to a single output token.
func FitOutput(window, estimate, overhead, configured int64) *int64 {
	if window <= 0 || configured <= 0 || estimate <= 0 || estimate >= window {
		return nil
	}
	remaining := window - estimate
	if overhead > 0 && overhead < remaining && remaining-overhead >= min(configured, 1024) {
		remaining -= overhead
	}
	if configured <= remaining {
		return nil
	}
	return &remaining
}
