package usage

import (
	"regexp"
	"strings"

	"cpa-quota-manager/internal/storage"
)

// Price tiers besides the standard one.
const (
	TierFast = "fast" // fast mode
	TierLong = "long" // prompt above the model's long-context limit
)

// price is in US dollars per million tokens. Cache writes follow from the input
// price: 1.25 times for a lifetime of 5 minutes, twice for 1 hour.
type price struct{ input, cacheRead, output float64 }

// prices are Anthropic's API prices as of 2026-12-28, from
// https://platform.claude.com/docs/en/about-claude/pricing
// A model that is added here is priced for the past as well.
var prices = map[string]price{
	"claude-fable-5-2":  {8, 0.20, 40},
	"claude-mythos-5-2": {8, 0.20, 40},
	"claude-fable-5-1":  {10, 0.25, 50},
	"claude-mythos-5-1": {10, 0.25, 50},
	"claude-fable-5":    {10, 1, 50},
	"claude-mythos-5":   {10, 1, 50},
	"claude-opus-5-6":   {4, 0.20, 20},
	"claude-opus-5-5":   {4, 0.20, 20},
	"claude-opus-5":     {5, 0.50, 25},
	"claude-opus-4-8":   {5, 0.50, 25},
	"claude-opus-4-7":   {5, 0.50, 25},
	"claude-opus-4-6":   {5, 0.50, 25},
	"claude-opus-4-5":   {5, 0.50, 25},
	"claude-opus-4-1":   {15, 1.50, 75},
	"claude-opus-4":     {15, 1.50, 75},
	"claude-sonnet-5-6": {2, 0.10, 10},
	"claude-sonnet-5-5": {2, 0.10, 10},
	"claude-sonnet-5":   {2, 0.20, 10},
	"claude-sonnet-4-6": {3, 0.30, 15},
	"claude-sonnet-4-5": {3, 0.30, 15},
	"claude-sonnet-4":   {3, 0.30, 15},
	"claude-haiku-5-5":  {0.10, 0.01, 0.50},
	"claude-haiku-4-5":  {1, 0.10, 5},
}

// longPrices apply to a whole request whose prompt, cache included, has more
// than limit tokens. Other models cost the same at any length.
var longPrices = map[string]struct {
	limit int64
	price
}{
	"claude-haiku-5-5": {100_000, price{0.50, 0.05, 2.50}},
}

// fastFactor is the same for every model that offers fast mode.
const fastFactor = 2

// Cost returns what u would cost at API prices. ok is false when the price of
// the model is not known.
func Cost(u storage.Usage) (usd float64, ok bool) {
	p, ok := prices[u.Model]
	if u.Tier == TierLong {
		l, long := longPrices[u.Model]
		p, ok = l.price, long
	}
	usd = (p.input*(float64(u.Input)+1.25*float64(u.CacheWrite5m)+2*float64(u.CacheWrite1h)) +
		p.cacheRead*float64(u.CacheRead) + p.output*float64(u.Output)) / 1e6
	if u.Tier == TierFast {
		usd *= fastFactor
	}
	return usd, ok
}

// A model may carry a thinking level, "claude-x(high)", and a release date.
var modelSuffix = regexp.MustCompile(`(-\d{8})?(\(.*\))?$`)

func baseModel(name string) string {
	return modelSuffix.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "")
}
