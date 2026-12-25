package contextengine

import "testing"

func TestFitOutput(t *testing.T) {
	for _, tc := range []struct{ window, estimate, extra, limit, want int64 }{
		{8192, 5200, 500, 4096, 2492}, {8192, 5200, 0, 4096, 2992}, {8192, 4096, 0, 4096, 0},
		{8192, 5200, 99999, 4096, 2992}, {8192, 5200, 2991, 4096, 2992}, {0, 100, 40, 90, 0}, {8192, 4000, 1000, 0, 0},
	} {
		got := FitOutput(tc.window, tc.estimate, tc.extra, tc.limit)
		if got == nil && tc.want != 0 || got != nil && *got != tc.want {
			t.Fatalf("fit %+v got %v", tc, got)
		}
	}
}
