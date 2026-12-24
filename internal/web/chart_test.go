package web

import (
	"testing"
	"time"

	"cpa-quota-manager/internal/storage"
)

func TestChartGapsPeakAndTicks(t *testing.T) {
	from := time.Date(2026, 12, 10, 9, 30, 0, 0, time.Local)
	to := from.AddDate(0, 0, 7)
	val := func(v float64) *float64 { return &v }
	snaps := []storage.Snapshot{
		{AccountID: "a", At: from.Add(time.Hour), FiveUtil: val(20)},
		{AccountID: "a", At: from.Add(2 * time.Hour), FiveUtil: val(72)},
		{AccountID: "a", At: from.Add(48 * time.Hour), FiveUtil: val(5)}, // alone after a long gap
		{AccountID: "a", At: from.Add(49 * time.Hour)},                   // unknown is not zero
	}
	c := buildChart(small, "x", []seriesInput{{"a", "A", 3}}, snaps, five, from, to, 60)
	s := c.Series[0]
	if c.Empty || s.Peak != "72%" || s.Slot != 3 || len(s.Dots) != 1 {
		t.Fatalf("unexpected series %+v", s)
	}
	if len(c.XTicks) < 2 || len(c.XTicks) > 5 {
		t.Fatalf("%d date labels", len(c.XTicks))
	}
	if c.XTicks[0].Pos <= padL || c.XTicks[len(c.XTicks)-1].Pos > c.Right() {
		t.Errorf("labels leave the plot: %+v", c.XTicks)
	}
	for _, d := range []time.Duration{time.Hour, 24 * time.Hour, 48 * time.Hour, 90 * 24 * time.Hour} {
		for _, sz := range []size{small, wide} {
			if n := len(xTicks(from, from.Add(d), sz)); n > int(sz.W/110)+1 {
				t.Errorf("%v at width %v has %d labels", d, sz.W, n)
			}
		}
	}
	if !buildChart(wide, "x", []seriesInput{{"b", "B", 1}}, snaps, five, from, to, 0).Empty {
		t.Error("a series without readings must be empty")
	}
}
