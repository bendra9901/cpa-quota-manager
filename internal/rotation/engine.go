// Package rotation contains the account state machine: it takes accounts out of
// CLIProxyAPI's rotation when they reach a quota threshold and puts them back
// after a verified reset. It only ever re-enables accounts it disabled itself.
package rotation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"

	"cpa-quota-manager/internal/cliproxy"
	"cpa-quota-manager/internal/config"
	"cpa-quota-manager/internal/quota"
	"cpa-quota-manager/internal/storage"
)

const (
	actorManager  = "quota-manager"
	actorUser     = "user"
	actorExternal = "external"

	// errorAfter consecutive failures turn Unknown into Error.
	errorAfter = 3
	// Unchanged usage is still recorded this often so charts have no gaps.
	snapshotHeartbeat = 30 * time.Minute
	default429Backoff = 5 * time.Minute
	max429Backoff     = time.Hour
	// A remote write must finish even if shutdown starts meanwhile.
	writeGrace = 45 * time.Second
	// After an interrupted disable, updated_at must fall in this window after
	// the recorded intent to prove that the disable was ours.
	evidenceBefore = 2 * time.Second
	evidenceAfter  = 60 * time.Second
)

type Engine struct {
	Config func() config.Quota
	API    cliproxy.API
	DB     *storage.DB
	Log    *slog.Logger
	Now    func() time.Time
	// Balance is read in every cycle. New switches it off.
	Balance func() config.Balance
	// Observe forbids every automatic remote change, whatever the configuration.
	Observe bool
	// RetryBackoff is the first delay between transient retries.
	RetryBackoff time.Duration

	cycleMu sync.Mutex // one polling cycle at a time
	mu      sync.Mutex // guards state transitions, shared with manual actions

	limiter  sync.Mutex
	pausedTo map[string]time.Time
	lastSnap map[string]storage.Snapshot
}

func New(cfg func() config.Quota, api cliproxy.API, db *storage.DB, log *slog.Logger) *Engine {
	return &Engine{
		Config: cfg, API: api, DB: db, Log: log, Now: time.Now, RetryBackoff: time.Second,
		Balance:  func() config.Balance { return config.Balance{} },
		pausedTo: map[string]time.Time{}, lastSnap: map[string]storage.Snapshot{},
	}
}

// Result summarises one cycle.
type Result struct {
	Accounts, Checked, Failed int
	// Wake is the earliest cooldown verification time, zero if none.
	Wake time.Time
}

// Event writes an audit event and the matching log line.
func (e *Engine) Event(ctx context.Context, level slog.Level, kind, accountID, msg string) {
	e.Log.Log(ctx, level, msg, "event", kind, "account", accountID)
	ev := storage.Event{At: e.Now(), Level: strings.ToLower(level.String()), Kind: kind, AccountID: accountID, Message: msg}
	if err := e.DB.AddEvent(context.WithoutCancel(ctx), ev); err != nil {
		e.Log.Error("cannot store audit event", "error", err)
	}
}

// Cycle discovers accounts, reconciles them with CLIProxyAPI, retrieves usage
// and applies the policy.
func (e *Engine) Cycle(ctx context.Context) (Result, error) {
	e.cycleMu.Lock()
	defer e.cycleMu.Unlock()

	creds, err := e.API.Credentials(ctx)
	if err != nil {
		return Result{}, err
	}
	accounts, err := e.sync(ctx, creds)
	if err != nil {
		return Result{}, err
	}

	cfg := e.Config()
	type reading struct {
		usage quota.Usage
		err   error
		skip  bool
	}
	readings := make([]reading, len(accounts))
	sem := make(chan struct{}, max(1, cfg.MaxConcurrentRequests))
	var wg sync.WaitGroup
	for i, a := range accounts {
		if !quota.Effective(cfg, a.Overrides).Monitor || e.paused(a.ID) {
			readings[i].skip = true
			continue
		}
		sem <- struct{}{}
		wg.Go(func() {
			defer func() {
				if p := recover(); p != nil {
					readings[i].err = fmt.Errorf("internal error: %v", p)
				}
				<-sem
			}()
			readings[i].usage, readings[i].err = quota.Fetch(ctx, e.API, a.AuthIndex, cfg.RetryCount, e.RetryBackoff)
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}

	res := Result{Accounts: len(accounts)}
	var snaps []storage.Snapshot
	var errs []error
	for i, a := range accounts {
		r := readings[i]
		var applyErr error
		switch {
		case r.skip && quota.Effective(e.Config(), a.Overrides).Monitor:
			applyErr = e.applyPaused(ctx, a.ID) // rate limited
		case r.skip:
			applyErr = e.applyUnmonitored(ctx, a.ID)
		case r.err != nil:
			res.Failed++
			applyErr = e.applyFailure(ctx, a.ID, r.err)
		default:
			res.Checked++
			var cur storage.Account
			if cur, applyErr = e.applyUsage(ctx, a.ID, r.usage); cur.ID != "" {
				if s, ok := e.snapshot(cur); ok {
					snaps = append(snaps, s)
				}
			}
		}
		if applyErr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.DisplayName(), applyErr))
		}
	}
	if err := e.DB.AddSnapshots(ctx, snaps); err != nil {
		errs = append(errs, err)
	}
	if err := e.balance(ctx, creds); err != nil {
		errs = append(errs, fmt.Errorf("balance usage: %w", err))
	}
	e.finish(ctx, &res)
	return res, errors.Join(errs...)
}

// finish computes the next cooldown wake-up and warns when nothing is left.
func (e *Engine) finish(ctx context.Context, res *Result) {
	list, err := e.DB.Accounts(ctx)
	if err != nil {
		return
	}
	now, buffer := e.Now(), e.buffer()
	available, present := 0, 0
	for _, a := range list {
		if !a.Present {
			continue
		}
		present++
		if !a.RemoteDisabled {
			available++
		}
		if !a.State.Cooldown() {
			continue
		}
		for _, r := range []time.Time{a.CooldownFiveReset, a.CooldownSevenReset} {
			if r.IsZero() {
				continue
			}
			if w := r.Add(buffer); w.After(now) && (res.Wake.IsZero() || w.Before(res.Wake)) {
				res.Wake = w
			}
		}
	}
	if present > 0 && available == 0 {
		e.Log.Warn("no Claude account is currently available for new requests", "accounts", present)
	}
}

func (e *Engine) buffer() time.Duration {
	return time.Duration(e.Config().ResetBufferMinutes) * time.Minute
}

func (e *Engine) paused(id string) bool {
	e.limiter.Lock()
	defer e.limiter.Unlock()
	return e.Now().Before(e.pausedTo[id])
}

// snapshot skips unchanged readings to avoid needless writes.
func (e *Engine) snapshot(a storage.Account) (storage.Snapshot, bool) {
	s := storage.Snapshot{AccountID: a.ID, At: e.Now(), FiveUtil: a.FiveUtil, FiveReset: a.FiveReset, SevenUtil: a.SevenUtil, SevenReset: a.SevenReset, State: a.State, Reason: a.Reason}
	prev, seen := e.lastSnap[a.ID]
	if seen && s.At.Sub(prev.At) < snapshotHeartbeat {
		cmp := prev
		cmp.At = s.At
		// Anthropic jitters resets_at by fractions of a second on every call.
		cmp.FiveReset, cmp.SevenReset = s.FiveReset, s.SevenReset
		if reflect.DeepEqual(cmp, s) {
			return s, false
		}
	}
	e.lastSnap[a.ID] = s
	return s, true
}

// sync stores discovered accounts and reconciles their enabled/disabled flag.
func (e *Engine) sync(ctx context.Context, creds []cliproxy.Credential) ([]storage.Account, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	known, err := e.DB.Accounts(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]storage.Account, len(known))
	for _, a := range known {
		byID[a.ID] = a
	}
	var out []storage.Account
	seen := map[string]bool{}
	for _, c := range creds {
		if !c.IsClaudeOAuth() || seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		a, exists := byID[c.ID]
		before := a
		if !exists {
			a = storage.Account{ID: c.ID, State: storage.Unknown, Reason: "discovered, waiting for the first quota check"}
		}
		describe(&a, c)
		trans := e.reconcile(&a, c)
		if !exists || !reflect.DeepEqual(before, a) {
			if err := e.DB.SaveAccount(ctx, a, trans...); err != nil {
				return nil, err
			}
		}
		if !exists {
			e.Event(ctx, slog.LevelInfo, "account.discovered", a.ID, "account discovered: "+a.DisplayName())
		}
		e.logTransitions(ctx, trans)
		out = append(out, a)
	}
	for _, a := range known {
		if a.Present && !seen[a.ID] {
			a.Present = false
			if err := e.DB.SaveAccount(ctx, a); err != nil {
				return nil, err
			}
			e.Event(ctx, slog.LevelWarn, "account.missing", a.ID, "account is no longer listed by CLIProxyAPI: "+a.DisplayName())
		}
	}
	return out, nil
}

func describe(a *storage.Account, c cliproxy.Credential) {
	a.Name, a.AuthIndex, a.Email, a.Present = c.Name, c.AuthIndex, c.Email, true
	a.RemoteDisabled, a.RequiresSignIn = c.Disabled, c.RequiresSignIn
	a.Plan = strings.TrimSpace(c.OrgType)
	if c.RateLimitTier != "" {
		a.Plan = strings.TrimSpace(a.Plan + " " + c.RateLimitTier)
	}
}

// reconcile aligns the stored state with what CLIProxyAPI actually reports.
func (e *Engine) reconcile(a *storage.Account, c cliproxy.Credential) []storage.Transition {
	pending, pendingState := a.PendingOp, a.PendingState
	a.PendingOp, a.PendingState = storage.PendingNone, ""

	if c.Disabled {
		switch {
		case pending == storage.PendingDisable && pendingState == storage.ManuallyDisabled:
			return e.move(a, storage.ManuallyDisabled, storage.OwnerUser, "disabled by the user (completed before an interruption)", actorUser)
		case pending == storage.PendingDisable && ourWrite(a.PendingAt, c.UpdatedAt):
			return e.move(a, pendingState, storage.OwnerManager, "quota threshold reached (completed before an interruption)", actorManager)
		case pending == storage.PendingDisable:
			clearCooldown(a)
			return e.move(a, storage.ExternallyDisabled, storage.OwnerExternal,
				"disabled, but it cannot be proven that Quota Manager did it; use `accounts adopt` or `accounts enable`", actorExternal)
		case a.State.Cooldown() && a.Owner == storage.OwnerManager,
			a.State == storage.ManuallyDisabled, a.State == storage.ExternallyDisabled:
			return nil
		default:
			return e.move(a, storage.ExternallyDisabled, storage.OwnerExternal, "disabled outside Quota Manager", actorExternal)
		}
	}

	switch {
	case pending == storage.PendingEnable:
		return e.move(a, storage.Active, storage.OwnerNone, "enabled (completed before an interruption)", actorManager)
	case a.State.Cooldown():
		// Someone overruled the cooldown. Respect it until the window resets
		// instead of fighting over the flag on every poll.
		setOverride(a)
		return e.move(a, storage.Active, storage.OwnerNone, "enabled outside Quota Manager during cooldown", actorExternal)
	case a.State == storage.ManuallyDisabled, a.State == storage.ExternallyDisabled:
		return e.move(a, storage.Active, storage.OwnerNone, "enabled outside Quota Manager", actorExternal)
	case pending == storage.PendingDisable:
		clearCooldown(a) // the write never arrived; the policy will decide again
	}
	return nil
}

func ourWrite(intent, updated time.Time) bool {
	return !intent.IsZero() && !updated.IsZero() &&
		!updated.Before(intent.Add(-evidenceBefore)) && !updated.After(intent.Add(evidenceAfter))
}

// setOverride suspends enforcement until the exceeded windows have reset, or
// until usage is seen below the limits when no reset time is known.
func setOverride(a *storage.Account) {
	a.Override = true
	a.OverrideUntil = later(a.CooldownFiveReset, a.CooldownSevenReset)
}

func later(x, y time.Time) time.Time {
	if x.After(y) {
		return x
	}
	return y
}

func clearCooldown(a *storage.Account) {
	a.CooldownStartedAt, a.CooldownFiveReset, a.CooldownSevenReset = time.Time{}, time.Time{}, time.Time{}
}

// move changes the state in memory and returns the transition to persist.
func (e *Engine) move(a *storage.Account, to storage.State, owner storage.Owner, reason, actor string) []storage.Transition {
	from := a.State
	a.State, a.Owner, a.Reason = to, owner, reason
	if !to.Cooldown() {
		clearCooldown(a)
	}
	if from == to {
		return nil
	}
	a.PrevState = from
	return []storage.Transition{{AccountID: a.ID, At: e.Now(), From: from, To: to, Reason: reason, Actor: actor}}
}

func (e *Engine) logTransitions(ctx context.Context, list []storage.Transition) {
	for _, t := range list {
		kind, level := "account.state", slog.LevelInfo
		switch {
		case t.To.Cooldown() && !t.From.Cooldown():
			kind = "cooldown.started"
		case t.From.Cooldown() && t.To == storage.Active:
			kind = "account.reactivated"
		case t.To == storage.Error || t.To == storage.ExternallyDisabled:
			level = slog.LevelWarn
		}
		e.Event(ctx, level, kind, t.AccountID, fmt.Sprintf("%s -> %s: %s", t.From, t.To, t.Reason))
	}
}

func (e *Engine) save(ctx context.Context, a storage.Account, trans []storage.Transition) error {
	if err := e.DB.SaveAccount(ctx, a, trans...); err != nil {
		return err
	}
	e.logTransitions(ctx, trans)
	return nil
}

// saveMove changes the state first and persists the result afterwards.
func (e *Engine) saveMove(ctx context.Context, a *storage.Account, to storage.State, owner storage.Owner, reason, actor string) error {
	trans := e.move(a, to, owner, reason, actor)
	return e.save(ctx, *a, trans)
}

func (e *Engine) applyFailure(ctx context.Context, id string, cause error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, err := e.DB.Account(ctx, id)
	if err != nil {
		return err
	}
	a.LastCheckAt = e.Now()
	a.Failures++
	changed := a.LastError != cause.Error()
	a.LastError = cause.Error()

	status := 0
	var qe *quota.Error
	if errors.As(cause, &qe) {
		status = qe.Status
		if status == 429 {
			wait := qe.RetryAfter
			if wait <= 0 {
				wait = default429Backoff << min(a.Failures-1, 4)
			}
			e.limiter.Lock()
			e.pausedTo[id] = e.Now().Add(min(wait, max429Backoff))
			e.limiter.Unlock()
		}
	}
	if u, over := e.stillOver(a); over && status != 401 && status != 403 {
		if changed {
			e.Event(ctx, slog.LevelWarn, "quota.error", id, "quota check failed, using the last reading: "+cause.Error())
		}
		return e.decide(ctx, &a, u)
	}
	var trans []storage.Transition
	// Disabled accounts keep their state: a failed check proves nothing.
	if !a.RemoteDisabled {
		to := storage.Unknown
		if status == 401 || status == 403 || a.Failures >= errorAfter {
			to = storage.Error
		}
		if a.State != storage.Error || to == storage.Error {
			trans = e.move(&a, to, storage.OwnerNone, cause.Error(), actorManager)
		}
	}
	if err := e.save(ctx, a, trans); err != nil {
		return err
	}
	if changed {
		e.Event(ctx, slog.LevelWarn, "quota.error", id, "quota check failed: "+cause.Error())
	}
	return nil
}

// stillOver reports whether the last verified reading proves that an enabled
// account is over its limit now. Usage cannot fall before its window resets, so
// such a reading stays valid until then. It never proves the opposite.
func (e *Engine) stillOver(a storage.Account) (quota.Usage, bool) {
	u, now := quota.LastUsage(a), e.Now()
	if u.Five != nil && !now.Before(u.Five.ResetsAt) {
		u.Five = nil
	}
	if u.Seven != nil && !now.Before(u.Seven.ResetsAt) {
		u.Seven = nil
	}
	r := quota.Evaluate(quota.Effective(e.Config(), a.Overrides), u)
	return u, !a.RemoteDisabled && r.Verdict == quota.Exceeded
}

// applyPaused handles accounts that are not queried because Anthropic rate
// limited them. Their state stands unless the last reading is over a limit,
// for example because the limit was lowered meanwhile.
func (e *Engine) applyPaused(ctx context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, err := e.DB.Account(ctx, id)
	if err != nil {
		return err
	}
	if u, over := e.stillOver(a); over {
		return e.decide(ctx, &a, u)
	}
	return nil
}

func ptr(w *quota.Window) (*float64, time.Time) {
	if w == nil {
		return nil, time.Time{}
	}
	v := w.Utilization
	return &v, w.ResetsAt
}

func (e *Engine) applyUsage(ctx context.Context, id string, u quota.Usage) (storage.Account, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, err := e.DB.Account(ctx, id)
	if err != nil {
		return storage.Account{}, err
	}
	now := e.Now()
	a.FiveUtil, a.FiveReset = ptr(u.Five)
	a.SevenUtil, a.SevenReset = ptr(u.Seven)
	a.LastCheckAt, a.LastSuccessAt, a.LastError, a.Failures = now, now, "", 0
	for _, w := range u.Warnings {
		e.Log.Warn("usage response field ignored", "account", id, "detail", w)
	}
	e.Log.Debug("quota retrieved", "account", id, "five_hour", show(a.FiveUtil), "seven_day", show(a.SevenUtil))
	err = e.decide(ctx, &a, u)
	return a, err
}

// applyUnmonitored handles accounts whose monitoring is switched off.
func (e *Engine) applyUnmonitored(ctx context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, err := e.DB.Account(ctx, id)
	if err != nil {
		return err
	}
	return e.decide(ctx, &a, quota.Usage{})
}

func show(v *float64) string {
	if v == nil {
		return "unknown"
	}
	return fmt.Sprintf("%.1f%%", *v)
}

// decide applies the policy to one account. e.mu must be held.
func (e *Engine) decide(ctx context.Context, a *storage.Account, u quota.Usage) error {
	cfg := e.Config()
	set := quota.Effective(cfg, a.Overrides)
	r := quota.Evaluate(set, u)
	if a.State.Cooldown() && a.Owner == storage.OwnerManager {
		return e.decideCooldown(ctx, a, u, set, r)
	}
	if a.RemoteDisabled {
		return e.save(ctx, *a, nil) // disabled by someone else: observe only
	}

	if a.Override && (r.Verdict == quota.WithinLimits || r.Verdict == quota.NotMonitored ||
		(!a.OverrideUntil.IsZero() && e.Now().After(a.OverrideUntil))) {
		a.Override, a.OverrideUntil = false, time.Time{}
	}
	switch r.Verdict {
	case quota.NotMonitored:
		return e.saveMove(ctx, a, storage.Active, storage.OwnerNone, "quota monitoring is off", actorManager)
	case quota.Undetermined:
		return e.saveMove(ctx, a, storage.Unknown, storage.OwnerNone, "usage data is incomplete", actorManager)
	case quota.WithinLimits:
		return e.saveMove(ctx, a, storage.Active, storage.OwnerNone, "within limits", actorManager)
	}

	reason := exceededReason(set, u, r)
	if a.Override {
		return e.saveMove(ctx, a, storage.Active, storage.OwnerNone, "enabled by the user despite "+reason, actorManager)
	}
	if e.Observe || cfg.MonitorOnly {
		first := !strings.HasPrefix(a.Reason, "monitor only:")
		err := e.saveMove(ctx, a, storage.Active, storage.OwnerNone, "monitor only: would disable, "+reason, actorManager)
		if first && err == nil {
			e.Event(ctx, slog.LevelWarn, "threshold.reached", a.ID, a.Reason)
		}
		return err
	}
	e.Event(ctx, slog.LevelWarn, "threshold.reached", a.ID, reason)

	a.CooldownStartedAt = e.Now()
	a.CooldownFiveReset, a.CooldownSevenReset = time.Time{}, time.Time{}
	if r.Five == quota.Reached {
		a.CooldownFiveReset = u.Five.ResetsAt
	}
	if r.Seven == quota.Reached {
		a.CooldownSevenReset = u.Seven.ResetsAt
	}
	to := cooldownState(r.Five == quota.Reached, r.Seven == quota.Reached)
	return e.setRemote(ctx, a, true, to, storage.OwnerManager, reason, actorManager)
}

func cooldownState(five, seven bool) storage.State {
	switch {
	case five && seven:
		return storage.CooldownBoth
	case seven:
		return storage.Cooldown7Day
	default:
		return storage.Cooldown5Hour
	}
}

func exceededReason(s quota.Settings, u quota.Usage, r quota.Result) string {
	var parts []string
	if r.Five == quota.Reached {
		parts = append(parts, fmt.Sprintf("5-hour usage %.1f%% >= %g%%", u.Five.Utilization, s.Five.Threshold))
	}
	if r.Seven == quota.Reached {
		parts = append(parts, fmt.Sprintf("7-day usage %.1f%% >= %g%%", u.Seven.Utilization, s.Seven.Threshold))
	}
	return strings.Join(parts, ", ")
}

func (e *Engine) decideCooldown(ctx context.Context, a *storage.Account, u quota.Usage, set quota.Settings, r quota.Result) error {
	release := r.Verdict == quota.NotMonitored || r.AllClear ||
		(set.Release == config.ReleasePolicy && r.Verdict == quota.WithinLimits)
	if release {
		now, buffer := e.Now(), e.buffer()
		settling := func(reset time.Time) bool {
			return !reset.IsZero() && !now.Before(reset) && now.Before(reset.Add(buffer))
		}
		switch {
		case r.Verdict != quota.NotMonitored && (settling(a.CooldownFiveReset) || settling(a.CooldownSevenReset)):
			a.Reason = "quota reset detected, waiting for the verification buffer"
			return e.save(ctx, *a, nil)
		case a.RequiresSignIn:
			a.Reason = "quota is clear, but CLIProxyAPI reports that this account must sign in again"
			return e.save(ctx, *a, nil)
		case e.Observe || e.Config().MonitorOnly:
			a.Reason = "monitor only: would reactivate"
			return e.save(ctx, *a, nil)
		}
		reason := "verified usage is below the limits (5-hour " + show(a.FiveUtil) + ", 7-day " + show(a.SevenUtil) + ")"
		if r.Verdict == quota.NotMonitored {
			reason = "quota monitoring was switched off"
		} else {
			e.Event(ctx, slog.LevelInfo, "quota.reset", a.ID, "quota reset verified: "+reason)
		}
		return e.setRemote(ctx, a, false, storage.Active, storage.OwnerNone, reason, actorManager)
	}

	// Still cooling down. A window that was the cause stays one while unknown.
	wasFive := a.State == storage.Cooldown5Hour || a.State == storage.CooldownBoth
	wasSeven := a.State == storage.Cooldown7Day || a.State == storage.CooldownBoth
	five := r.Five == quota.Reached || (wasFive && r.Five == quota.NoData)
	seven := r.Seven == quota.Reached || (wasSeven && r.Seven == quota.NoData)
	if !five && !seven {
		return e.save(ctx, *a, nil) // nothing reached, but not everything is known
	}
	if r.Five == quota.Reached && !u.Five.ResetsAt.IsZero() {
		a.CooldownFiveReset = u.Five.ResetsAt
	}
	if r.Seven == quota.Reached && !u.Seven.ResetsAt.IsZero() {
		a.CooldownSevenReset = u.Seven.ResetsAt
	}
	if !five {
		a.CooldownFiveReset = time.Time{}
	}
	if !seven {
		a.CooldownSevenReset = time.Time{}
	}
	reason := exceededReason(set, u, r)
	if reason == "" {
		reason = a.Reason
	}
	return e.saveMove(ctx, a, cooldownState(five, seven), storage.OwnerManager, reason, actorManager)
}

// fresh returns the live credential for an account.
func (e *Engine) fresh(ctx context.Context, id string) (cliproxy.Credential, error) {
	creds, err := e.API.Credentials(ctx)
	if err != nil {
		return cliproxy.Credential{}, err
	}
	for _, c := range creds {
		if c.ID == id {
			return c, nil
		}
	}
	return cliproxy.Credential{}, errors.New("CLIProxyAPI no longer lists this account")
}

// setRemote performs the only remote mutation in the program:
// check live state -> persist intent -> PATCH -> verify -> commit.
// e.mu must be held. The account passed in is updated in place.
func (e *Engine) setRemote(ctx context.Context, a *storage.Account, disabled bool, to storage.State, owner storage.Owner, reason, actor string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeGrace)
	defer cancel()
	// abort records that nothing changed remotely.
	abort := func() {
		a.PendingOp, a.PendingState = storage.PendingNone, ""
		if disabled {
			clearCooldown(a)
		}
		if err := e.DB.SaveAccount(ctx, *a); err != nil {
			e.Log.Error("cannot store account", "account", a.ID, "error", err)
		}
	}
	cred, err := e.fresh(ctx, a.ID)
	if err != nil {
		abort()
		return err
	}
	if cred.Disabled == disabled && actor == actorManager {
		// Somebody changed it since the cycle began: treat it as their change.
		describe(a, cred)
		if disabled {
			clearCooldown(a)
		}
		trans := e.reconcile(a, cred)
		return e.save(ctx, *a, trans)
	}
	op := storage.PendingEnable
	if disabled {
		op = storage.PendingDisable
	}
	if cred.Disabled != disabled {
		a.PendingOp, a.PendingAt, a.PendingState = op, e.Now(), to
		if err := e.DB.SaveAccount(ctx, *a); err != nil {
			return err // no intent on disk, no remote change
		}
		if err := e.API.SetDisabled(ctx, cred, disabled); err != nil {
			if cliproxy.NotApplied(err) {
				abort()
			}
			// Otherwise the intent stays on disk and the next cycle reconciles it.
			e.Event(ctx, slog.LevelError, "account.change_failed", a.ID, fmt.Sprintf("could not %s account: %v", op, err))
			return err
		}
		if cred, err = e.fresh(ctx, a.ID); err != nil {
			return fmt.Errorf("verify %s: %w", op, err)
		}
		if cred.Disabled != disabled {
			return fmt.Errorf("verify %s: CLIProxyAPI still reports the previous state", op)
		}
	}
	describe(a, cred)
	a.PendingOp, a.PendingState = storage.PendingNone, ""
	return e.saveMove(ctx, a, to, owner, reason, actor)
}

// Disable takes an account out of rotation on the user's behalf. It is never
// reactivated automatically.
func (e *Engine) Disable(ctx context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, err := e.DB.Account(ctx, id)
	if err != nil {
		return err
	}
	a.Override, a.OverrideUntil = false, time.Time{}
	return e.setRemote(ctx, &a, true, storage.ManuallyDisabled, storage.OwnerUser, "disabled by the user", actorUser)
}

// Enable puts an account back on the user's behalf. If it is over a limit,
// enforcement is suspended until that window resets.
func (e *Engine) Enable(ctx context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, err := e.DB.Account(ctx, id)
	if err != nil {
		return err
	}
	u := quota.LastUsage(a)
	if a.State.Cooldown() {
		setOverride(&a)
	} else if r := quota.Evaluate(quota.Effective(e.Config(), a.Overrides), u); r.Verdict == quota.Exceeded {
		a.Override, a.OverrideUntil = true, time.Time{}
		if r.Five == quota.Reached {
			a.OverrideUntil = u.Five.ResetsAt
		}
		if r.Seven == quota.Reached {
			a.OverrideUntil = later(a.OverrideUntil, u.Seven.ResetsAt)
		}
	}
	return e.setRemote(ctx, &a, false, storage.Active, storage.OwnerNone, "enabled by the user", actorUser)
}

// Adopt hands a disabled account over to Quota Manager, which will reactivate
// it once usage is verified below the limits. It is the explicit answer to an
// ownership that could not be established automatically.
func (e *Engine) Adopt(ctx context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, err := e.DB.Account(ctx, id)
	if err != nil {
		return err
	}
	cred, err := e.fresh(ctx, id)
	if err != nil {
		return err
	}
	if !cred.Disabled {
		return errors.New("the account is enabled; there is nothing to adopt")
	}
	if a.State.Cooldown() && a.Owner == storage.OwnerManager {
		return nil
	}
	describe(&a, cred)
	u := quota.LastUsage(a)
	r := quota.Evaluate(quota.Effective(e.Config(), a.Overrides), u)
	trans := e.move(&a, cooldownState(r.Five == quota.Reached, r.Seven == quota.Reached), storage.OwnerManager,
		"handed over to Quota Manager by the user", actorUser)
	a.CooldownStartedAt = e.Now()
	if r.Five == quota.Reached {
		a.CooldownFiveReset = u.Five.ResetsAt
	}
	if r.Seven == quota.Reached {
		a.CooldownSevenReset = u.Seven.ResetsAt
	}
	return e.save(ctx, a, trans)
}
