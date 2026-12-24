package web

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"cpa-quota-manager/internal/storage"
)

// Charts are rendered on the server as SVG, so no chart library is shipped.
const (
	padL, padR, padT, padB = 44.0, 12.0, 10.0, 26.0
	buckets                = 240
	maxSeries              = 8 // distinct validated colours
	gapLimit               = 70 * time.Minute
)

// Drawing sizes. Text keeps its size because each fits its own column width.
var (
	wide  = size{900, 240}
	small = size{440, 170}
)

type size struct{ W, H float64 }

type tick struct {
	Pos    float64
	Label  string
	Anchor string
}

type series struct {
	Slot int
	Name string
	Path string
	Peak string
	Dots []point
}

type point struct{ X, Y float64 }

type chart struct {
	size
	Title          string
	Series         []series
	XTicks, YTicks []tick
	Limit          float64 // y position, 0 when no limit applies
	LimitLabel     string
	Data           string // JSON for the hover readout
	Empty          bool
}

type seriesInput struct {
	ID, Name string
	Slot     int
}

func five(s storage.Snapshot) *float64  { return s.FiveUtil }
func seven(s storage.Snapshot) *float64 { return s.SevenUtil }

func (c chart) Right() float64  { return c.W - padR }
func (c chart) Bottom() float64 { return c.H - padB }

// xTicks puts labels on local midnights, or on round hours for short periods.
func xTicks(from, to time.Time, sz size) []tick {
	from, to = from.Local(), to.Local()
	span, most := to.Sub(from), sz.W/110
	day := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.Local)
	hours, days, layout := 0, int(math.Ceil(span.Hours()/24/most)), "02 Jan"
	if span <= 48*time.Hour {
		days, layout = 0, "15:04"
		for _, hours = range []int{4, 6, 12} {
			if span.Hours()/float64(hours) <= most {
				break
			}
		}
	}
	var out []tick
	for i := 0; ; i++ {
		t := time.Date(day.Year(), day.Month(), day.Day()+i*days, i*hours, 0, 0, 0, time.Local)
		if !t.Before(to) {
			return out
		}
		if t.Before(from) {
			continue
		}
		p := tick{padL + float64(t.Sub(from))/float64(span)*(sz.W-padL-padR), t.Format(layout), "middle"}
		if p.Pos > sz.W-padR-20 {
			p.Anchor = "end"
		}
		out = append(out, p)
	}
}

// buildChart plots one usage window for several accounts on a shared time axis.
func buildChart(sz size, title string, in []seriesInput, snaps []storage.Snapshot, pick func(storage.Snapshot) *float64, from, to time.Time, limit float64) chart {
	c := chart{size: sz, Title: title, Empty: true}
	plotW, plotH := sz.W-padL-padR, sz.H-padT-padB
	step := to.Sub(from) / buckets
	if step <= 0 {
		return c
	}
	index := map[string]int{}
	for i, s := range in {
		index[s.ID] = i
	}
	grid := make([][]*float64, len(in))
	for i := range grid {
		grid[i] = make([]*float64, buckets)
	}
	top := 100.0
	for _, s := range snaps {
		i, ok := index[s.AccountID]
		v := pick(s)
		if !ok || v == nil || s.At.Before(from) || !s.At.Before(to) {
			continue
		}
		b := min(int(s.At.Sub(from)/step), buckets-1)
		// Keep the peak of each bucket: averaging would hide a limit breach.
		if cur := grid[i][b]; cur == nil || *v > *cur {
			grid[i][b] = v
		}
		top = max(top, *v)
		c.Empty = false
	}
	top = math.Ceil(top/20) * 20
	x := func(b int) float64 { return padL + (float64(b)+0.5)/buckets*plotW }
	y := func(v float64) float64 { return padT + (1-v/top)*plotH }

	type jsonSeries struct {
		Name string     `json:"n"`
		Slot int        `json:"c"`
		V    []*float64 `json:"v"`
	}
	data := struct {
		T []int64      `json:"t"`
		S []jsonSeries `json:"s"`
	}{}
	for b := range buckets {
		data.T = append(data.T, from.Add(step*time.Duration(b)+step/2).UnixMilli())
	}
	maxGap := int(gapLimit/step) + 1
	for i, s := range in {
		var path strings.Builder
		out := series{Slot: s.Slot, Name: s.Name}
		prev, run, peak := -1, 0, 0.0
		var last point
		flush := func() {
			if run == 1 { // a lone reading has no line, so mark it
				out.Dots = append(out.Dots, last)
			}
			run = 0
		}
		for b, v := range grid[i] {
			if v == nil {
				continue
			}
			cmd := "L"
			if prev < 0 || b-prev > maxGap {
				flush()
				cmd = "M"
			}
			last = point{x(b), y(*v)}
			fmt.Fprintf(&path, "%s%.1f %.1f", cmd, last.X, last.Y)
			prev = b
			run++
			peak = max(peak, *v)
		}
		flush()
		out.Path = path.String()
		if prev >= 0 {
			out.Peak = fmt.Sprintf("%.0f%%", peak)
		}
		c.Series = append(c.Series, out)
		data.S = append(data.S, jsonSeries{s.Name, s.Slot, grid[i]})
	}
	for v := 0.0; v <= top; v += top / 5 {
		c.YTicks = append(c.YTicks, tick{Pos: y(v), Label: fmt.Sprintf("%.0f%%", v)})
	}
	c.XTicks = xTicks(from, to, sz)
	if limit > 0 {
		c.Limit, c.LimitLabel = y(limit), fmt.Sprintf("limit %g%%", limit)
	}
	raw, _ := json.Marshal(data)
	c.Data = string(raw)
	return c
}
