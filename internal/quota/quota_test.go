package quota

import (
	"context"
	"testing"
	"time"

	"cpa-quota-manager/internal/cliproxy"
	"cpa-quota-manager/internal/config"
	"cpa-quota-manager/internal/storage"
)

func win(v float64) *Window { return &Window{Utilization: v} }

func settings(mode string, five, seven bool) Settings {
	return Settings{Monitor: true, Five: config.Window{Enabled: five, Threshold: 60}, Seven: config.Window{Enabled: seven, Threshold: 80}, Mode: mode, Release: config.ReleaseAllClear}
}

func TestEvaluate(t *testing.T) {
	off := settings("or", true, true)
	off.Monitor = false
	for name, c := range map[string]struct {
		s       Settings
		u       Usage
		want    Verdict
		clear   bool
		f, sevn Level
	}{
		"five below":               {settings("or", true, true), Usage{Five: win(59.9), Seven: win(10)}, WithinLimits, true, Below, Below},
		"five exactly at limit":    {settings("or", true, true), Usage{Five: win(60), Seven: win(10)}, Exceeded, false, Reached, Below},
		"seven exactly at limit":   {settings("or", true, true), Usage{Five: win(1), Seven: win(80)}, Exceeded, false, Below, Reached},
		"or: both":                 {settings("or", true, true), Usage{Five: win(99), Seven: win(99)}, Exceeded, false, Reached, Reached},
		"or: reached plus unknown": {settings("or", true, true), Usage{Five: win(70)}, Exceeded, false, Reached, NoData},
		"or: below plus unknown":   {settings("or", true, true), Usage{Five: win(5)}, Undetermined, false, Below, NoData},
		"and: only five":           {settings("and", true, true), Usage{Five: win(60), Seven: win(50)}, WithinLimits, false, Reached, Below},
		"and: both":                {settings("and", true, true), Usage{Five: win(60), Seven: win(80)}, Exceeded, false, Reached, Reached},
		"and: reached + unknown":   {settings("and", true, true), Usage{Five: win(60)}, Undetermined, false, Reached, NoData},
		"and: only five enabled":   {settings("and", true, false), Usage{Five: win(60), Seven: win(0)}, Exceeded, false, Reached, Ignored},
		"five disabled is ignored": {settings("or", false, true), Usage{Five: win(100), Seven: win(10)}, WithinLimits, true, Ignored, Below},
		"seven only":               {settings("or", false, true), Usage{Seven: win(81)}, Exceeded, false, Ignored, Reached},
		"both disabled":            {settings("or", false, false), Usage{Five: win(100), Seven: win(100)}, NotMonitored, false, Ignored, Ignored},
		"account monitoring off":   {off, Usage{Five: win(100), Seven: win(100)}, NotMonitored, false, Ignored, Ignored},
		"nothing known":            {settings("or", true, true), Usage{}, Undetermined, false, NoData, NoData},
	} {
		t.Run(name, func(t *testing.T) {
			r := Evaluate(c.s, c.u)
			if r.Verdict != c.want || r.AllClear != c.clear || r.Five != c.f || r.Seven != c.sevn {
				t.Fatalf("got %+v", r)
			}
		})
	}
}

func TestEffectiveInheritance(t *testing.T) {
	g := config.Default().Quota
	fifty, ninety, no, and := 50.0, 90.0, false, "and"
	if s := Effective(g, storage.Overrides{}); s.Five.Threshold != 60 || s.Seven.Threshold != 80 || s.Mode != "or" || !s.Monitor {
		t.Fatalf("no overrides must equal global: %+v", s)
	}
	if s := Effective(g, storage.Overrides{FiveThreshold: &fifty}); s.Five.Threshold != 50 || s.Seven.Threshold != 80 {
		t.Fatalf("account A: %+v", s)
	}
	if s := Effective(g, storage.Overrides{SevenThreshold: &ninety, Mode: &and}); s.Five.Threshold != 60 || s.Seven.Threshold != 90 || s.Mode != "and" {
		t.Fatalf("account B: %+v", s)
	}
	if s := Effective(g, storage.Overrides{Monitor: &no}); s.Monitor {
		t.Fatal("account C must not be monitored")
	}
	g.FiveHour.Threshold = 70
	if s := Effective(g, storage.Overrides{SevenThreshold: &ninety}); s.Five.Threshold != 70 {
		t.Fatal("inherited values must follow the global setting")
	}
}

func TestParse(t *testing.T) {
	u, err := Parse(`{"five_hour":{"utilization":35.5,"resets_at":"2026-12-24T19:00:00.123456+07:00"},"seven_day":{"utilization":"42%","resets_at":null},"seven_day_opus":null,"new_field":[1]}`)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 12, 24, 12, 0, 0, 123456000, time.UTC); u.Five.Utilization != 35.5 || !u.Five.ResetsAt.Equal(want) || u.Five.ResetsAt.Location() != time.UTC {
		t.Fatalf("five: %+v", u.Five)
	}
	if u.Seven.Utilization != 42 || !u.Seven.ResetsAt.IsZero() {
		t.Fatalf("seven: %+v", u.Seven)
	}

	u, err = Parse(`{"five_hour":{"utilization":10,"resets_at":"tomorrow"},"seven_day":null}`)
	if err != nil || u.Five == nil || !u.Five.ResetsAt.IsZero() || u.Seven != nil || len(u.Warnings) != 1 {
		t.Fatalf("invalid timestamp: %+v %v", u, err)
	}

	// None of these may be read as zero usage.
	for _, body := range []string{``, `[]`, `null`, `{}`, `<html>`, `{"error":{"type":"x"}}`, `{"five_hour":{"utilization":null}}`, `{"five_hour":{},"seven_day":{"utilization":-1}}`, `{"five_hour":{"utilization":"NaN"}}`, `{"five_hour":5}`} {
		if u, err := Parse(body); err == nil {
			t.Errorf("Parse(%q) = %+v, want an error", body, u)
		}
	}
}

type stub struct {
	cliproxy.API
	resp  []cliproxy.UpstreamResponse
	calls int
}

func (s *stub) ClaudeUsage(context.Context, string) (cliproxy.UpstreamResponse, error) {
	i := min(s.calls, len(s.resp)-1)
	s.calls++
	return s.resp[i], nil
}

func TestFetchRetries(t *testing.T) {
	good := cliproxy.UpstreamResponse{StatusCode: 200, Body: `{"five_hour":{"utilization":1}}`}
	for name, c := range map[string]struct {
		status, calls int
		ok            bool
	}{"503 is retried": {503, 2, true}, "401 is final": {401, 1, false}, "403 is final": {403, 1, false}, "429 is not hammered": {429, 1, false}, "404 is final": {404, 1, false}} {
		t.Run(name, func(t *testing.T) {
			s := &stub{resp: []cliproxy.UpstreamResponse{{StatusCode: c.status, Header: map[string][]string{"retry-after": {"90"}}}, good}}
			_, err := Fetch(t.Context(), s, "i", 3, 0)
			if s.calls != c.calls || (err == nil) != c.ok {
				t.Fatalf("calls=%d err=%v", s.calls, err)
			}
			if c.status == 429 && err.(*Error).RetryAfter != 90*time.Second {
				t.Fatal("Retry-After was lost")
			}
		})
	}
	s := &stub{resp: []cliproxy.UpstreamResponse{{StatusCode: 500}}}
	if _, err := Fetch(t.Context(), s, "i", 2, 0); err == nil || s.calls != 3 {
		t.Fatalf("retry limit: calls=%d err=%v", s.calls, err)
	}
}
