// Package quota retrieves Claude usage and evaluates it against thresholds.
package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cpa-quota-manager/internal/cliproxy"
	"cpa-quota-manager/internal/config"
	"cpa-quota-manager/internal/storage"
)

// Window is one verified usage window. A zero ResetsAt means "not reported".
type Window struct {
	Utilization float64
	ResetsAt    time.Time
}

// Usage holds the windows Anthropic returned. nil means unknown, never zero.
type Usage struct {
	Five, Seven *Window
	Warnings    []string
}

// Error is a failed quota retrieval. It never implies any usage value.
type Error struct {
	Status     int // provider HTTP status, 0 when the request did not complete
	RetryAfter time.Duration
	Msg        string
}

func (e *Error) Error() string { return e.Msg }

// Parse reads the /api/oauth/usage body, tolerating missing and extra fields.
func Parse(body string) (Usage, error) {
	var raw struct {
		Five  json.RawMessage `json:"five_hour"`
		Seven json.RawMessage `json:"seven_day"`
	}
	var u Usage
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		return u, errors.New("usage response is not a JSON object")
	}
	u.Five = parseWindow("five_hour", raw.Five, &u.Warnings)
	u.Seven = parseWindow("seven_day", raw.Seven, &u.Warnings)
	if u.Five == nil && u.Seven == nil {
		return u, errors.New("usage response has neither five_hour nor seven_day utilization")
	}
	return u, nil
}

func parseWindow(name string, raw json.RawMessage, warnings *[]string) *Window {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	warn := func(msg string) { *warnings = append(*warnings, name+": "+msg) }
	var w struct {
		Utilization any `json:"utilization"`
		ResetsAt    any `json:"resets_at"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		warn("unexpected format")
		return nil
	}
	var v float64
	switch x := w.Utilization.(type) {
	case float64:
		v = x
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(x), "%")), 64)
		if err != nil {
			warn("utilization is not a number")
			return nil
		}
		v = f
	default:
		return nil
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		warn("utilization is out of range")
		return nil
	}
	out := &Window{Utilization: v}
	switch x := w.ResetsAt.(type) {
	case nil:
	case string:
		if t, err := time.Parse(time.RFC3339, x); err == nil {
			out.ResetsAt = t.UTC()
		} else if x != "" {
			warn("resets_at is not a valid timestamp")
		}
	default:
		warn("resets_at is not a valid timestamp")
	}
	return out
}

// Fetch retrieves usage for one account, retrying only transient failures.
func Fetch(ctx context.Context, api cliproxy.API, authIndex string, retries int, backoff time.Duration) (Usage, error) {
	for attempt := 0; ; attempt++ {
		u, err, transient := fetchOnce(ctx, api, authIndex)
		if err == nil || !transient || attempt >= retries || ctx.Err() != nil {
			return u, err
		}
		delay := backoff << min(attempt, 5)
		if delay > 0 {
			delay += rand.N(delay/2 + 1)
		}
		select {
		case <-ctx.Done():
			return Usage{}, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func fetchOnce(ctx context.Context, api cliproxy.API, authIndex string) (_ Usage, err error, transient bool) {
	resp, err := api.ClaudeUsage(ctx, authIndex)
	if err != nil {
		return Usage{}, &Error{Msg: err.Error()}, !cliproxy.NotApplied(err)
	}
	switch s := resp.StatusCode; {
	case s >= 200 && s < 300:
		u, err := Parse(resp.Body)
		if err != nil {
			return Usage{}, &Error{Status: s, Msg: err.Error()}, false
		}
		return u, nil, false
	case s == http.StatusUnauthorized:
		return Usage{}, &Error{Status: s, Msg: "Anthropic rejected the account token (401); CLIProxyAPI may need to refresh it or the account must sign in again"}, false
	case s == http.StatusForbidden:
		return Usage{}, &Error{Status: s, Msg: "Anthropic denied access to usage data (403)"}, false
	case s == http.StatusTooManyRequests:
		return Usage{}, &Error{Status: s, RetryAfter: resp.RetryAfter(time.Now()), Msg: "Anthropic rate limited the usage request (429)"}, false
	default:
		return Usage{}, &Error{Status: s, Msg: fmt.Sprintf("usage request failed with HTTP %d", s)}, s >= 500
	}
}

// Settings are the effective limits for one account.
type Settings struct {
	Monitor     bool
	Five, Seven config.Window
	Mode        string
	Release     string
}

// Effective merges per-account overrides over the global configuration.
func Effective(g config.Quota, o storage.Overrides) Settings {
	s := Settings{Monitor: true, Five: g.FiveHour, Seven: g.SevenDay, Mode: g.EnforcementMode, Release: g.CooldownRelease}
	if o.Monitor != nil {
		s.Monitor = *o.Monitor
	}
	if o.FiveThreshold != nil {
		s.Five.Threshold = *o.FiveThreshold
	}
	if o.SevenThreshold != nil {
		s.Seven.Threshold = *o.SevenThreshold
	}
	if o.Mode != nil {
		s.Mode = *o.Mode
	}
	if o.Release != nil {
		s.Release = *o.Release
	}
	return s
}

// ValidateOverrides checks user-supplied per-account settings.
func ValidateOverrides(o storage.Overrides) error {
	for _, t := range []*float64{o.FiveThreshold, o.SevenThreshold} {
		if t != nil && !config.ValidThreshold(*t) {
			return errors.New("thresholds must be between 1 and 100")
		}
	}
	if o.Mode != nil && !config.ValidMode(*o.Mode) {
		return errors.New("enforcement mode must be \"or\" or \"and\"")
	}
	if o.Release != nil && !config.ValidRelease(*o.Release) {
		return errors.New("cooldown release must be \"all_clear\" or \"policy\"")
	}
	return nil
}

// Level is the verdict for a single window.
type Level int

const (
	Ignored Level = iota // monitoring of this window is off
	NoData               // enabled, but the usage is unknown
	Below
	Reached
)

// Verdict is the policy outcome.
type Verdict int

const (
	NotMonitored Verdict = iota
	Undetermined
	WithinLimits
	Exceeded
)

type Result struct {
	Five, Seven Level
	Verdict     Verdict
	// AllClear is true only when every enabled window is known and below.
	AllClear bool
}

func level(on bool, w *Window, threshold float64) Level {
	switch {
	case !on:
		return Ignored
	case w == nil:
		return NoData
	case w.Utilization >= threshold:
		return Reached
	default:
		return Below
	}
}

// Evaluate applies the enforcement policy. Unknown data never counts as safe
// and never counts as exceeded.
func Evaluate(s Settings, u Usage) Result {
	r := Result{
		Five:  level(s.Monitor && s.Five.Enabled, u.Five, s.Five.Threshold),
		Seven: level(s.Monitor && s.Seven.Enabled, u.Seven, s.Seven.Threshold),
	}
	var enabled, reached, below int
	for _, l := range []Level{r.Five, r.Seven} {
		if l != Ignored {
			enabled++
		}
		if l == Reached {
			reached++
		}
		if l == Below {
			below++
		}
	}
	r.AllClear = enabled > 0 && below == enabled
	and := s.Mode == config.ModeAND
	switch {
	case enabled == 0:
		r.Verdict = NotMonitored
	case and && reached == enabled, !and && reached > 0:
		r.Verdict = Exceeded
	case and && below > 0, !and && below == enabled:
		r.Verdict = WithinLimits
	default:
		r.Verdict = Undetermined
	}
	return r
}

// ApproachMargin is how close (in points) usage may get before it is flagged.
const ApproachMargin = 10

// Approaching reports whether an enabled window is close to its threshold.
func Approaching(s Settings, u Usage) bool {
	near := func(w config.Window, v *Window) bool {
		return s.Monitor && w.Enabled && v != nil && v.Utilization < w.Threshold && v.Utilization >= w.Threshold-ApproachMargin
	}
	return near(s.Five, u.Five) || near(s.Seven, u.Seven)
}

// LastUsage rebuilds the last verified usage from a stored account.
func LastUsage(a storage.Account) Usage {
	var u Usage
	if a.FiveUtil != nil {
		u.Five = &Window{*a.FiveUtil, a.FiveReset}
	}
	if a.SevenUtil != nil {
		u.Seven = &Window{*a.SevenUtil, a.SevenReset}
	}
	return u
}
