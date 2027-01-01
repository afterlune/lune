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

func TestCalendarAndIntervalZoneChanges(t *testing.T) {
	oldZone := time.FixedZone("old", -5*3600)
	date := time.Date(2027, 3, 13, 9, 15, 0, 0, oldZone)
	r := Rule{Frequency: "daily", Next: date}
	if d := r.Deadline(); d.Hour() != 9 || d.Minute() != 15 || d.Day() != 13 || d.Location() != time.Local {
		t.Fatal(d)
	}
	r.Frequency = "interval"
	if !r.Deadline().Equal(date) {
		t.Fatal("shifted absolute interval")
	}
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip(err)
	}
	orig := time.Local
	time.Local = ny
	defer func() { time.Local = orig }()
	r.Frequency = "daily"
	r.advance(date)
	if r.Next.Hour() != 9 || r.Next.Sub(date) != 23*time.Hour {
		t.Fatal("DST", r.Next)
	}
	r.Next = time.Date(2027, 3, 13, 2, 30, 0, 0, ny)
	r.advance(r.Next)
	if r.Next != time.Date(2027, 3, 15, 2, 30, 0, 0, ny) {
		t.Fatal("nonexistent time shifted subsequent days", r.Next)
	}
	r.Frequency = "weekly"
	r.Next = time.Date(2027, 3, 7, 2, 30, 0, 0, ny)
	r.advance(r.Next)
	if r.Next != time.Date(2027, 3, 21, 2, 30, 0, 0, ny) {
		t.Fatal("nonexistent time shifted subsequent weeks", r.Next)
	}
	r.Frequency = "daily"
	r.Next = time.Date(2027, 11, 7, 1, 30, 0, 0, ny)
	r.advance(r.Next)
	if r.Next != time.Date(2027, 11, 8, 1, 30, 0, 0, ny) {
		t.Fatal("repeated clock ran twice", r.Next)
	}
}
