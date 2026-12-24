package rotation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"time"

	"cpa-quota-manager/internal/cliproxy"
	"cpa-quota-manager/internal/quota"
	"cpa-quota-manager/internal/storage"
)

// metaBalance stores the balanceState.
const metaBalance = "balance"

// staleAfter is the least age at which a usage reading stops being trusted.
const staleAfter = 15 * time.Minute

// balanceState is what must survive a restart while balancing is on.
type balanceState struct {
	// Main is the account in use, which CLIProxyAPI picks first.
	Main string `json:"main,omitempty"`
	// Original holds the priorities from before balancing, to put them back.
	Original map[string]int `json:"original,omitempty"`
}

type candidate struct {
	id       string
	eligible bool // CLIProxyAPI can use it now
	stale    bool // the usage could not be read for a while
	// Usage in percent, nil when unknown.
	five, seven *float64
}

// rank returns all accounts in the order CLIProxyAPI should use them, or nil
// when none can be used. The main account stays first until its 7-day usage is
// gap points above the lowest one or until it cannot be used any more. Accounts
// with a fresh reading come before the others: an old low number would keep an
// account first while nothing can stop it at its limits.
func rank(list []candidate, main string, gap float64) []string {
	group := func(c candidate) int {
		switch {
		case !c.eligible:
			return 3
		case c.seven == nil:
			return 2
		case c.stale:
			return 1
		}
		return 0
	}
	value := func(v *float64) float64 {
		if v == nil {
			return 100
		}
		return *v
	}
	list = slices.Clone(list)
	slices.SortFunc(list, func(a, b candidate) int {
		order := cmp.Compare(group(a), group(b))
		if order == 0 && group(a) < 2 {
			order = cmp.Or(cmp.Compare(*a.seven, *b.seven), cmp.Compare(value(a.five), value(b.five)))
		}
		return cmp.Or(order, cmp.Compare(a.id, b.id))
	})
	if len(list) == 0 || !list[0].eligible {
		return nil
	}
	lowest := list[0]
	if i := slices.IndexFunc(list, func(c candidate) bool { return c.id == main }); i > 0 {
		m := list[i]
		if group(m) == group(lowest) && (m.seven == nil || *m.seven < *lowest.seven+gap) {
			list = slices.Insert(slices.Delete(list, i, i+1), 0, m)
		}
	}
	out := make([]string, len(list))
	for i, c := range list {
		out[i] = c.id
	}
	return out
}

func (e *Engine) balanceState(ctx context.Context) (balanceState, error) {
	var st balanceState
	raw, err := e.DB.Meta(ctx, metaBalance)
	if err == nil && raw != "" {
		err = json.Unmarshal([]byte(raw), &st)
	}
	if err != nil {
		return st, fmt.Errorf("read the balancing state: %w", err)
	}
	if st.Original == nil {
		st.Original = map[string]int{}
	}
	return st, nil
}

func (e *Engine) saveBalance(ctx context.Context, st balanceState) error {
	raw, err := json.Marshal(st)
	if err == nil {
		err = e.DB.SetMeta(ctx, metaBalance, string(raw))
	}
	if err != nil {
		return fmt.Errorf("store the balancing state: %w", err)
	}
	return nil
}

// BalanceState returns the ID of the account in use, or "" when there is none,
// and whether CLIProxyAPI still has priorities that must be restored.
func (e *Engine) BalanceState(ctx context.Context) (main string, applied bool, err error) {
	st, err := e.balanceState(ctx)
	return st.Main, len(st.Original) > 0, err
}

// balance orders the accounts by usage through their priority in CLIProxyAPI,
// or puts the original priorities back once balancing is off.
func (e *Engine) balance(ctx context.Context, creds []cliproxy.Credential) error {
	cfg := e.Config()
	if e.Observe || cfg.MonitorOnly {
		return nil
	}
	st, err := e.balanceState(ctx)
	if err != nil {
		return err
	}
	byID := map[string]cliproxy.Credential{}
	for _, c := range creds {
		if c.IsClaudeOAuth() {
			byID[c.ID] = c
		}
	}
	// Finish what was started even if the program is asked to stop meanwhile.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeGrace)
	defer cancel()
	bal := e.Balance()
	if !bal.Enabled {
		return e.restorePriorities(ctx, st, byID)
	}

	accounts, err := e.DB.Accounts(ctx)
	if err != nil {
		return err
	}
	maxAge := max(staleAfter, 3*time.Duration(cfg.PollIntervalMinutes)*time.Minute)
	known := map[string]storage.Account{}
	var list []candidate
	for _, a := range accounts {
		known[a.ID] = a
		if _, listed := byID[a.ID]; !listed {
			continue
		}
		c := candidate{id: a.ID, eligible: !a.RemoteDisabled && !a.RequiresSignIn}
		if quota.Effective(cfg, a.Overrides).Monitor {
			c.five, c.seven, c.stale = a.FiveUtil, a.SevenUtil, e.Now().Sub(a.LastSuccessAt) > maxAge
		}
		list = append(list, c)
	}
	order := rank(list, st.Main, float64(bal.MinGap))
	if order == nil {
		return nil
	}

	added := false
	for _, id := range order {
		if _, ok := st.Original[id]; !ok {
			st.Original[id], added = byID[id].Priority, true
		}
	}
	if added {
		if err := e.saveBalance(ctx, st); err != nil {
			return err
		}
	}
	// Stay above the highest original priority, so that no other credential, such
	// as a paid API key kept as a fallback, moves ahead of these accounts.
	base := st.Original[order[0]]
	for _, id := range order {
		base = max(base, st.Original[id])
	}
	var errs []error
	for i, id := range order {
		if want := base + len(order) - i; byID[id].Priority != want {
			if err := e.API.SetPriority(ctx, byID[id], want); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", known[id].DisplayName(), err))
				if i == 0 {
					break // without its main account the new order makes no sense
				}
			}
		}
		if i == 0 && st.Main != id {
			old, had := known[st.Main]
			st.Main = id
			if err := e.saveBalance(ctx, st); err != nil {
				return err
			}
			msg := fmt.Sprintf("%s is used first now (7-day usage %s)", known[id].DisplayName(), percent(known[id].SevenUtil))
			if had {
				msg += fmt.Sprintf(", instead of %s (%s, %s)", old.DisplayName(), percent(old.SevenUtil), old.State)
			}
			e.Event(ctx, slog.LevelInfo, "balance.switched", id, msg)
		}
	}
	return errors.Join(errs...)
}

// restorePriorities undoes balancing. What fails is tried again next cycle.
func (e *Engine) restorePriorities(ctx context.Context, st balanceState, byID map[string]cliproxy.Credential) error {
	if st.Main == "" && len(st.Original) == 0 {
		return nil
	}
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(st.Original)) {
		// A deleted account has nothing left to restore.
		if c, listed := byID[id]; listed && c.Priority != st.Original[id] {
			if err := e.API.SetPriority(ctx, c, st.Original[id]); err != nil {
				errs = append(errs, fmt.Errorf("%s: restore the priority: %w", c.Name, err))
				continue
			}
		}
		delete(st.Original, id)
	}
	st.Main = ""
	if err := e.saveBalance(ctx, st); err != nil {
		return errors.Join(append(errs, err)...)
	}
	if len(errs) == 0 {
		e.Event(ctx, slog.LevelInfo, "balance.restored", "", "balancing is off; the original priorities are back")
	}
	return errors.Join(errs...)
}

func percent(v *float64) string {
	if v == nil {
		return "unknown"
	}
	return strconv.FormatFloat(*v, 'f', -1, 64) + "%"
}
