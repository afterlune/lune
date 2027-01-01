package automation

import (
	"testing"
	"time"
)

func TestNextDeadlineAndLimit(t *testing.T) {
	now := time.Date(2027, 1, 1, 9, 15, 0, 0, time.Local)
	for _, c := range []struct {
		frequency string
		minutes   int
		want      time.Time
	}{
		{"interval", 25, now.Add(25 * time.Minute)},
		{"daily", 0, now.AddDate(0, 0, 1)},
		{"weekly", 0, now.AddDate(0, 0, 7)},
	} {
		r := Rule{Frequency: c.frequency, Next: now, Minutes: c.minutes}
		r.advance(now)
		if !r.Next.Equal(c.want) {
			t.Fatal(c.frequency, r.Next)
		}
	}
	c := Catalog{Runs: []Run{{RuleID: "one", Status: "paused"}, {RuleID: "two", Status: "running"}}}
	if !c.busy("one") || !c.busy("other") {
		t.Fatal("ignored active runs")
	}
	c.Runs[0].Status = "completed"
	if c.busy("other") {
		t.Fatal("completed task blocked scheduling")
	}
}
