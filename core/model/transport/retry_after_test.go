package modeltransport

import (
	"net/http"
	"testing"
	"time"
)

func TestRetryAfterParsing(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for value, want := range map[string]time.Duration{"2": 2 * time.Second, now.Add(10 * time.Second).Format(http.TimeFormat): 10 * time.Second, "-1": 0, "invalid": 0, now.Add(-time.Hour).Format(http.TimeFormat): 0} {
		if got := retryAfter(value, now); got != want {
			t.Fatalf("%q: %v, want %v", value, got, want)
		}
	}
}
