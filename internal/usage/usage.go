// Package usage counts the tokens of Claude requests and what they would cost at
// Anthropic's API prices.
package usage

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"cpa-quota-manager/internal/storage"
)

// Parse reads the record CLIProxyAPI sends to plugins after each request. ok is
// false for records without Claude tokens. Everything that is not needed here,
// such as the client's key and the response headers, is left out.
func Parse(raw []byte) (u storage.Usage, ok bool, err error) {
	var r struct {
		Provider, AuthID                          string
		Model, ResponseModel, ResponseServiceTier string
		RequestedAt                               time.Time
		Detail                                    struct {
			InputTokens, OutputTokens, CacheReadTokens, CacheCreationTokens int64
			CacheCreation5mTokens, CacheCreation1hTokens                    int64
		}
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return u, false, fmt.Errorf("read the usage record: %w", err)
	}
	if !strings.EqualFold(r.Provider, "claude") {
		return u, false, nil
	}
	if r.RequestedAt.IsZero() {
		r.RequestedAt = time.Now()
	}
	d := r.Detail
	hour := max(d.CacheCreation1hTokens, 0)
	u = storage.Usage{
		Hour: r.RequestedAt.UTC().Truncate(time.Hour), AccountID: r.AuthID, Model: baseModel(cmp.Or(r.ResponseModel, r.Model)), Requests: 1,
		Input: max(d.InputTokens, 0), CacheRead: max(d.CacheReadTokens, 0), Output: max(d.OutputTokens, 0),
		// Writes of unknown lifetime have the default one, 5 minutes.
		CacheWrite1h: hour, CacheWrite5m: max(d.CacheCreationTokens-hour, d.CacheCreation5mTokens, 0),
	}
	if l, has := longPrices[u.Model]; has && u.Tokens()-u.Output > l.limit {
		u.Tier = TierLong
	} else if r.ResponseServiceTier == TierFast {
		u.Tier = TierFast
	}
	return u, u.Tokens() > 0, nil
}

// Total is a sum over accounts and models.
type Total struct {
	Requests   int64     `json:"requests"`
	Input      int64     `json:"input_tokens"`
	CacheWrite int64     `json:"cache_write_tokens"`
	CacheRead  int64     `json:"cache_read_tokens"`
	Output     int64     `json:"output_tokens"`
	Tokens     int64     `json:"total_tokens"`
	Cost       float64   `json:"cost_usd"`                  // at API prices
	Unpriced   int64     `json:"unpriced_tokens,omitempty"` // not in Cost: the price is not known
	Since      time.Time `json:"since,omitzero"`            // first hour with a request
}

func (t *Total) add(u storage.Usage) {
	t.Requests += u.Requests
	t.Input += u.Input
	t.CacheWrite += u.CacheWrite5m + u.CacheWrite1h
	t.CacheRead += u.CacheRead
	t.Output += u.Output
	t.Tokens += u.Tokens()
	if usd, ok := Cost(u); ok {
		t.Cost += usd
	} else {
		t.Unpriced += u.Tokens()
	}
	if t.Since.IsZero() || u.Hour.Before(t.Since) {
		t.Since = u.Hour
	}
}

func Sum(rows []storage.Usage) (t Total) {
	for _, u := range rows {
		t.add(u)
	}
	return t
}

// Group is the share of one account or model.
type Group struct {
	Name string
	Total
}

// By sums the rows with the same name, most expensive first.
func By(rows []storage.Usage, name func(storage.Usage) string) []Group {
	var out []Group
	at := map[string]int{}
	for _, u := range rows {
		n := name(u)
		i, ok := at[n]
		if !ok {
			i = len(out)
			at[n], out = i, append(out, Group{Name: n})
		}
		out[i].add(u)
	}
	slices.SortStableFunc(out, func(a, b Group) int {
		return cmp.Or(cmp.Compare(b.Cost, a.Cost), cmp.Compare(b.Tokens, a.Tokens))
	})
	return out
}

// Buffer holds usage until it is stored, so that CLIProxyAPI never waits for the
// database and nothing is lost while the engine restarts. Rows of the same hour,
// account and model are merged, which keeps it small.
type Buffer struct {
	mu    sync.Mutex
	rows  map[storage.Usage]storage.Usage
	ready chan struct{}
}

func NewBuffer() *Buffer {
	return &Buffer{rows: map[storage.Usage]storage.Usage{}, ready: make(chan struct{}, 1)}
}

func (b *Buffer) Add(u storage.Usage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := storage.Usage{Hour: u.Hour, AccountID: u.AccountID, Model: u.Model, Tier: u.Tier}
	sum, ok := b.rows[k]
	if !ok {
		sum = k
	}
	sum.Requests += u.Requests
	sum.Input += u.Input
	sum.CacheWrite5m += u.CacheWrite5m
	sum.CacheWrite1h += u.CacheWrite1h
	sum.CacheRead += u.CacheRead
	sum.Output += u.Output
	b.rows[k] = sum
	select {
	case b.ready <- struct{}{}:
	default:
	}
}

// Ready receives a value when there is something to store.
func (b *Buffer) Ready() <-chan struct{} { return b.ready }

// Flush hands everything to store and keeps it if that fails.
func (b *Buffer) Flush(store func([]storage.Usage) error) error {
	b.mu.Lock()
	rows := make([]storage.Usage, 0, len(b.rows))
	for _, u := range b.rows {
		rows = append(rows, u)
	}
	clear(b.rows)
	b.mu.Unlock()
	if len(rows) == 0 {
		return nil
	}
	err := store(rows)
	if err != nil {
		for _, u := range rows {
			b.Add(u)
		}
	}
	return err
}

// Short writes a number of tokens with three or four digits, such as 12.3K.
func Short(n int64) string {
	switch v := float64(n); {
	case n < 1000:
		return strconv.FormatInt(n, 10)
	case v < 999.95e3:
		return fmt.Sprintf("%.1fK", v/1e3)
	case v < 999.995e6:
		return fmt.Sprintf("%.2fM", v/1e6)
	default:
		return fmt.Sprintf("%.2fB", v/1e9)
	}
}

// Exact writes a number with thousands separators.
func Exact(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// USD writes an amount in dollars and cents.
func USD(v float64) string {
	if v > 0 && v < 0.01 {
		return "<$0.01"
	}
	cents := int64(math.Round(v * 100))
	return fmt.Sprintf("$%s.%02d", Exact(cents/100), cents%100)
}
