package terminaltext

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Provider checkpoints are opaque. Their serialized size is not a measured token count.
func Compacted(provider bool, before, after int64) string {
	return "Compacted · " + CompactionStats(provider, before, after)
}

func CompactionStats(provider bool, before, after int64) string {
	if provider {
		if before > 0 && after > 0 {
			return CompactTokens(before) + " → ~" + CompactTokens(after) + " · Server"
		}
		if before > 0 {
			return "Server · " + CompactTokens(before) + " before"
		}
		return "Server"
	}
	if before > 0 && after > 0 {
		return CompactTokens(before) + " → " + CompactTokens(after) + " · Local"
	}
	return "Local"
}

// CompactTokens formats token counts into human-readable compact strings (e.g. 500, 12.4k, 200k, 1M).
func CompactTokens(n int64) string {
	if n < 0 {
		n = 0
	}
	if n < 1000 {
		return strconv.FormatInt(n, 10)
	}
	if n < 1_000_000 {
		k := float64(n) / 1000.0
		if k >= 100 || math.Mod(k, 1) == 0 {
			return fmt.Sprintf("%.0fk", k)
		}
		str := fmt.Sprintf("%.1f", k)
		return strings.TrimRight(strings.TrimRight(str, "0"), ".") + "k"
	}
	m := float64(n) / 1_000_000.0
	if m >= 100 || math.Mod(m, 1) == 0 {
		return fmt.Sprintf("%.0fM", m)
	}
	str := fmt.Sprintf("%.1f", m)
	return strings.TrimRight(strings.TrimRight(str, "0"), ".") + "M"
}
