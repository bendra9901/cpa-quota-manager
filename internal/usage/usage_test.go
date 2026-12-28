package usage

import (
	"errors"
	"math"
	"testing"
	"time"

	"cpa-quota-manager/internal/storage"
)

const million = 1_000_000

func TestCostUsesEveryPriceOfTheModel(t *testing.T) {
	all := storage.Usage{Input: million, CacheWrite5m: million, CacheWrite1h: million, CacheRead: million, Output: million}
	for _, c := range []struct {
		model, tier string
		want        float64
	}{
		// Input + 5-minute write + 1-hour write + cache read + output.
		{"claude-opus-5-6", "", 4 + 5 + 8 + 0.20 + 20},
		{"claude-opus-5-6", TierFast, 2 * (4 + 5 + 8 + 0.20 + 20)},
		{"claude-fable-5-2", "", 8 + 10 + 16 + 0.20 + 40},
		{"claude-opus-5", "", 5 + 6.25 + 10 + 0.50 + 25},
		{"claude-sonnet-5-6", "", 2 + 2.5 + 4 + 0.10 + 10},
		{"claude-sonnet-5", "", 2 + 2.5 + 4 + 0.20 + 10},
		{"claude-haiku-5-5", "", 0.10 + 0.125 + 0.20 + 0.01 + 0.50},
		{"claude-haiku-5-5", TierLong, 0.50 + 0.625 + 1 + 0.05 + 2.50},
	} {
		all.Model, all.Tier = c.model, c.tier
		if got, ok := Cost(all); !ok || math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%s %q: $%v, %v; want $%v", c.model, c.tier, got, ok, c.want)
		}
	}
	if got, ok := Cost(storage.Usage{Model: "claude-next-9", Input: million}); ok || got != 0 {
		t.Errorf("an unknown model must have no price, got $%v", got)
	}
}

func TestParseRecord(t *testing.T) {
	at := time.Date(2026, 12, 28, 3, 59, 59, 0, time.UTC)
	const head = `{"RequestID":"r","Provider":"claude","AuthID":"claude-a.json","RequestedAt":"2026-12-28T10:59:59+07:00",`
	for name, c := range map[string]struct {
		body string
		want storage.Usage
	}{
		"cache writes by lifetime": {
			`"Model":"claude-opus-5-6","Detail":{"InputTokens":10,"OutputTokens":20,"ReasoningTokens":15,"CachedTokens":300,"CacheReadTokens":300,"CacheCreationTokens":70,"TotalTokens":400,"CacheCreation5mTokens":30,"CacheCreation1hTokens":40}}`,
			storage.Usage{Model: "claude-opus-5-6", Input: 10, CacheWrite5m: 30, CacheWrite1h: 40, CacheRead: 300, Output: 20},
		},
		"cache writes without lifetime are 5-minute writes": {
			`"Model":"claude-opus-5-6","Detail":{"OutputTokens":1,"CacheCreationTokens":70,"CacheCreation5mTokens":null,"CacheCreation1hTokens":null}}`,
			storage.Usage{Model: "claude-opus-5-6", CacheWrite5m: 70, Output: 1},
		},
		"the answering model counts, without its date": {
			`"Model":"claude-opus-5-6(high)","ResponseModel":"claude-haiku-4-5-20251001","Detail":{"InputTokens":1}}`,
			storage.Usage{Model: "claude-haiku-4-5", Input: 1},
		},
		"requested model without its suffix": {
			`"Model":"claude-opus-5-6(high)","Detail":{"InputTokens":1}}`,
			storage.Usage{Model: "claude-opus-5-6", Input: 1},
		},
		"fast mode": {
			`"Model":"claude-opus-5-5","ResponseServiceTier":"fast","Detail":{"InputTokens":1}}`,
			storage.Usage{Model: "claude-opus-5-5", Tier: TierFast, Input: 1},
		},
		"exactly 100,000 prompt tokens are not long": {
			`"Model":"claude-haiku-5-5","Detail":{"InputTokens":1,"CacheReadTokens":99999,"OutputTokens":5}}`,
			storage.Usage{Model: "claude-haiku-5-5", Input: 1, CacheRead: 99999, Output: 5},
		},
		"long prompt, cache included": {
			`"Model":"claude-haiku-5-5","Detail":{"InputTokens":1,"CacheReadTokens":99999,"CacheCreationTokens":1}}`,
			storage.Usage{Model: "claude-haiku-5-5", Tier: TierLong, Input: 1, CacheRead: 99999, CacheWrite5m: 1},
		},
		"other models have no long price": {
			`"Model":"claude-opus-5-6","Detail":{"InputTokens":900000}}`,
			storage.Usage{Model: "claude-opus-5-6", Input: 900000},
		},
	} {
		c.want.Hour, c.want.AccountID, c.want.Requests = at.Truncate(time.Hour), "claude-a.json", 1
		got, ok, err := Parse([]byte(head + c.body))
		if err != nil || !ok || got != c.want {
			t.Errorf("%s:\n got %+v, %v, %v\nwant %+v", name, got, ok, err, c.want)
		}
	}

	for name, body := range map[string]string{
		"another provider": `{"Provider":"codex","Model":"gpt-5.5","AuthID":"x","Detail":{"InputTokens":5}}`,
		"no tokens":        `{"Provider":"claude","Model":"claude-opus-5-6","AuthID":"x","Failed":true,"Detail":{}}`,
	} {
		if got, ok, err := Parse([]byte(body)); ok || err != nil {
			t.Errorf("%s must be ignored: %+v %v", name, got, err)
		}
	}
	if _, _, err := Parse([]byte("x")); err == nil {
		t.Error("broken JSON must be reported")
	}
	if got, ok, _ := Parse([]byte(`{"Provider":"claude","Model":"claude-opus-5-6","Detail":{"InputTokens":5}}`)); !ok || time.Since(got.Hour) > time.Hour+time.Minute {
		t.Errorf("a record without a time belongs to the current hour: %+v", got)
	}
}

func TestSum(t *testing.T) {
	first := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rows := []storage.Usage{
		{Hour: first.Add(time.Hour), AccountID: "a", Model: "claude-opus-5-6", Requests: 2, Input: million, CacheRead: 5 * million},
		{Hour: first, AccountID: "b", Model: "claude-opus-5-6", Requests: 1, Output: million},
		{Hour: first.Add(2 * time.Hour), AccountID: "a", Model: "claude-next-9", Requests: 1, Input: 7},
	}
	got := Sum(rows)
	if got.Tokens != 7*million+7 || got.Requests != 4 || got.Unpriced != 7 || !got.Since.Equal(first) || math.Abs(got.Cost-(4+1+20)) > 1e-9 {
		t.Fatalf("%+v", got)
	}
	if empty := Sum(nil); empty != (Total{}) {
		t.Errorf("%+v", empty)
	}

	by := By(rows, func(u storage.Usage) string { return u.AccountID })
	if len(by) != 2 {
		t.Fatalf("%+v", by)
	}
	if b, a := by[0], by[1]; b.Name != "b" || b.Cost != 20 || a.Name != "a" || a.Tokens != 6*million+7 || a.Unpriced != 7 {
		t.Errorf("groups, most expensive first: %+v", by)
	}
}

func TestBufferMergesAndKeepsWhatWasNotStored(t *testing.T) {
	b := NewBuffer()
	announced := func() bool {
		select {
		case <-b.Ready():
			return true
		default:
			return false
		}
	}
	if announced() {
		t.Fatal("an empty buffer has nothing to store")
	}
	row := storage.Usage{Hour: time.Unix(0, 0), AccountID: "a", Model: "m", Requests: 1, Input: 5}
	b.Add(row)
	b.Add(row)
	if !announced() {
		t.Fatal("not announced")
	}
	if err := b.Flush(func([]storage.Usage) error { return errors.New("disk full") }); err == nil {
		t.Fatal("the error was lost")
	}
	if !announced() {
		t.Fatal("rows that were not stored must be announced again")
	}
	b.Add(row)
	calls := 0
	store := func(got []storage.Usage) error {
		calls++
		if len(got) != 1 || got[0].Requests != 3 || got[0].Input != 15 {
			t.Errorf("%+v", got)
		}
		return nil
	}
	if err := b.Flush(store); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(store); err != nil || calls != 1 {
		t.Errorf("stored twice: %d calls, %v", calls, err)
	}
}

func TestFormat(t *testing.T) {
	for v, want := range map[int64]string{0: "0", 999: "999", 1000: "1.0K", 12_340: "12.3K", 999_949: "999.9K", 999_950: "1.00M", 1_234_567: "1.23M", 45_600_000_000: "45.60B"} {
		if got := Short(v); got != want {
			t.Errorf("Short(%d) = %s, want %s", v, got, want)
		}
	}
	for v, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567"} {
		if got := Exact(v); got != want {
			t.Errorf("Exact(%d) = %s, want %s", v, got, want)
		}
	}
	for v, want := range map[float64]string{0: "$0.00", 0.004: "<$0.01", 0.01: "$0.01", 999.999: "$1,000.00", 1234567.891: "$1,234,567.89"} {
		if got := USD(v); got != want {
			t.Errorf("USD(%v) = %s, want %s", v, got, want)
		}
	}
}
