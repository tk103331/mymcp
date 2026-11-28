package app

import (
	"testing"
	"time"

	"github.com/tk103331/mymcp/internal/store"
)

func TestUsageBars(t *testing.T) {
	now := time.Now()
	hour := now.Truncate(time.Hour)
	points := []*store.UsagePoint{
		{Bucket: hour.Format("2006-01-02T15:00"), Calls: 2, Errors: 1},
	}
	bars := usageBars(points, 24*time.Hour)
	if len(bars) != 24 {
		t.Fatalf("hourly bars = %d, want 24", len(bars))
	}
	last := bars[len(bars)-1]
	if last.calls != 2 || last.errors != 1 {
		t.Fatalf("last bar = %+v", last)
	}
	if last.label != hour.Format("15:00") {
		t.Fatalf("last label = %q", last.label)
	}
	if bars[0].calls != 0 || bars[0].label == "" {
		t.Fatalf("first bar = %+v", bars[0])
	}

	// Longer ranges sum the hours of one day and label by day.
	today := now.Format("2006-01-02")
	daily := []*store.UsagePoint{
		{Bucket: today + "T09:00", Calls: 4, Errors: 2},
		{Bucket: today + "T10:00", Calls: 1},
	}
	days := usageBars(daily, 7*24*time.Hour)
	if len(days) != 8 {
		t.Fatalf("daily bars = %d, want 8", len(days))
	}
	if got := days[len(days)-1]; got.calls != 5 || got.errors != 2 {
		t.Fatalf("today = %+v", got)
	}
	for i, bar := range days[:len(days)-1] {
		if bar.calls != 0 {
			t.Fatalf("day %d should be zero, got %+v", i, bar)
		}
	}
}
