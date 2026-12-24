package rotation

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"cpa-quota-manager/internal/cliproxy"
	"cpa-quota-manager/internal/config"
	"cpa-quota-manager/internal/storage"
	"cpa-quota-manager/tests/mock"
)

type rig struct {
	t      *testing.T
	e      *Engine
	db     *storage.DB
	path   string
	cfg    config.Quota
	now    time.Time
	srv    *mock.Server
	acc    *mock.Account
	client *cliproxy.Client
}

const id = "claude-a@example.com.json"

func newRig(t *testing.T) *rig {
	r := &rig{t: t, cfg: config.Default().Quota, now: time.Now(), path: filepath.Join(t.TempDir(), "q.db")}
	r.cfg.RetryCount = 0
	r.acc = &mock.Account{ID: id, Index: "a1", Email: "a@example.com", Five: 10, Seven: 10,
		FiveReset: r.now.Add(time.Hour).Truncate(time.Second), SevenReset: r.now.Add(50 * time.Hour).Truncate(time.Second), UpdatedAt: r.now.Add(-time.Hour)}
	r.srv = mock.New("secret", r.acc)
	ts := httptest.NewServer(r.srv)
	t.Cleanup(ts.Close)
	r.client = cliproxy.New(func() cliproxy.Settings {
		return cliproxy.Settings{BaseURL: ts.URL, Key: "secret", Timeout: 5 * time.Second}
	})
	r.restart()
	t.Cleanup(func() { r.db.Close() })
	return r
}

// restart simulates a new process over the same database.
func (r *rig) restart() {
	if r.db != nil {
		r.db.Close()
	}
	db, err := storage.Open(r.path)
	if err != nil {
		r.t.Fatal(err)
	}
	r.db = db
	r.e = New(func() config.Quota { return r.cfg }, r.client, db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.e.Now = func() time.Time { return r.now }
	r.e.RetryBackoff = 0
}

func (r *rig) cycle() storage.Account {
	r.t.Helper()
	if _, err := r.e.Cycle(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
	return r.get()
}

func (r *rig) get() storage.Account {
	r.t.Helper()
	a, err := r.db.Account(r.t.Context(), id)
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

func (r *rig) want(a storage.Account, s storage.State, o storage.Owner, disabled bool) {
	r.t.Helper()
	remote := false
	r.srv.Edit(func() { remote = r.acc.Disabled })
	if a.State != s || a.Owner != o || remote != disabled || a.RemoteDisabled != disabled {
		r.t.Fatalf("state=%s owner=%q remote=%v stored=%v reason=%q; want %s %q %v", a.State, a.Owner, remote, a.RemoteDisabled, a.Reason, s, o, disabled)
	}
}

func (r *rig) set(f func(a *mock.Account)) { r.srv.Edit(func() { f(r.acc) }) }

func (r *rig) patches(want ...string) {
	r.t.Helper()
	var got []string
	r.srv.Edit(func() { got = append(got, r.srv.Patches...) })
	if !reflect.DeepEqual(got, want) {
		r.t.Fatalf("patches %v, want %v", got, want)
	}
}

const (
	off = id + "=true"
	on  = id + "=false"
)

func TestFiveHourCooldownAndReset(t *testing.T) {
	r := newRig(t)
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
	r.set(func(a *mock.Account) { a.Five = 65 })
	a := r.cycle()
	r.want(a, storage.Cooldown5Hour, storage.OwnerManager, true)
	if !a.CooldownFiveReset.Equal(r.acc.FiveReset) || !a.CooldownSevenReset.IsZero() || a.PrevState != storage.Active || a.CooldownStartedAt.IsZero() {
		t.Fatalf("%+v", a)
	}
	r.cycle()
	r.cycle()
	r.patches(off) // no repeated calls

	// The reset time alone never reactivates the account.
	r.now = r.acc.FiveReset.Add(10 * time.Minute)
	r.want(r.cycle(), storage.Cooldown5Hour, storage.OwnerManager, true)

	r.set(func(a *mock.Account) { a.Five, a.FiveReset = 0, time.Time{} })
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
	r.patches(off, on)

	cd, err := r.db.Cooldowns(t.Context(), storage.Filter{})
	if err != nil || len(cd) != 1 || cd[0].EndedAt.IsZero() || cd[0].Kind != storage.Cooldown5Hour {
		t.Fatalf("%+v %v", cd, err)
	}
	tr, _ := r.db.Transitions(t.Context(), storage.Filter{})
	if len(tr) != 3 || tr[0].To != storage.Active || tr[1].To != storage.Cooldown5Hour {
		t.Fatalf("%+v", tr)
	}
}

func TestResetBufferDelaysReactivation(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 90 })
	r.cycle()
	r.set(func(a *mock.Account) { a.Five = 0 })
	r.now = r.acc.FiveReset.Add(time.Minute) // buffer is two minutes
	r.want(r.cycle(), storage.Cooldown5Hour, storage.OwnerManager, true)
	r.now = r.acc.FiveReset.Add(2 * time.Minute)
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
}

func TestWakeIsResetPlusBuffer(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 90 })
	res, err := r.e.Cycle(t.Context())
	if err != nil || !res.Wake.Equal(r.acc.FiveReset.Add(2*time.Minute)) {
		t.Fatalf("%v %v", res.Wake, err)
	}
}

func TestSevenDayCooldown(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Seven = 80 })
	r.want(r.cycle(), storage.Cooldown7Day, storage.OwnerManager, true)
	r.set(func(a *mock.Account) { a.Seven = 0 })
	r.now = r.acc.SevenReset.Add(time.Hour)
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
}

func TestBothCooldownsMustClear(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 70 })
	r.cycle()
	r.set(func(a *mock.Account) { a.Seven = 85 })
	a := r.cycle()
	r.want(a, storage.CooldownBoth, storage.OwnerManager, true)
	if a.CooldownFiveReset.IsZero() || a.CooldownSevenReset.IsZero() {
		t.Fatal("both reset times must be tracked")
	}
	r.set(func(a *mock.Account) { a.Five = 0 })
	r.now = r.acc.FiveReset.Add(time.Hour)
	r.want(r.cycle(), storage.Cooldown7Day, storage.OwnerManager, true)
	r.set(func(a *mock.Account) { a.Seven = 1 })
	r.now = r.acc.SevenReset.Add(time.Hour)
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
	r.patches(off, on)
}

func TestAndMode(t *testing.T) {
	for _, release := range []string{config.ReleaseAllClear, config.ReleasePolicy} {
		t.Run(release, func(t *testing.T) {
			r := newRig(t)
			r.cfg.EnforcementMode, r.cfg.CooldownRelease = config.ModeAND, release
			r.set(func(a *mock.Account) { a.Five = 60 })
			r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
			r.set(func(a *mock.Account) { a.Seven = 80 })
			r.want(r.cycle(), storage.CooldownBoth, storage.OwnerManager, true)
			r.set(func(a *mock.Account) { a.Five = 0 })
			r.now = r.acc.FiveReset.Add(time.Hour)
			if release == config.ReleaseAllClear {
				r.want(r.cycle(), storage.Cooldown7Day, storage.OwnerManager, true)
			} else {
				r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
			}
		})
	}
}

func TestFailuresNeverReactivateOrCountAsZero(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 70 })
	r.cycle()
	r.now = r.acc.FiveReset.Add(time.Hour)
	for _, f := range []func(a *mock.Account){
		func(a *mock.Account) { a.Status = 500 },
		func(a *mock.Account) { a.Status = 401 },
		func(a *mock.Account) { a.Status, a.Body = 200, `{}` },
		func(a *mock.Account) { a.Body = `{"five_hour":null,"seven_day":{"utilization":1,"resets_at":null}}` },
	} {
		r.set(f)
		a := r.cycle()
		r.want(a, storage.Cooldown5Hour, storage.OwnerManager, true)
	}
	r.patches(off)
}

func TestFailuresOnEnabledAccount(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Status = 503 })
	r.want(r.cycle(), storage.Unknown, storage.OwnerNone, false)
	r.cycle()
	if a := r.cycle(); a.State != storage.Error || a.Failures != 3 || a.FiveUtil != nil || a.LastError == "" {
		t.Fatalf("%+v", a)
	}
	r.set(func(a *mock.Account) { a.Status = 0 })
	if a := r.cycle(); a.State != storage.Active || a.Failures != 0 || a.LastError != "" {
		t.Fatalf("%+v", a)
	}
	r.set(func(a *mock.Account) { a.Status = 401 })
	if a := r.cycle(); a.State != storage.Error {
		t.Fatal("401 is an error at once")
	}
}

func TestRateLimitPausesOneAccount(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Status, a.RetryAfter = 429, "600" })
	r.cycle()
	r.now = r.now.Add(9 * time.Minute)
	r.cycle()
	calls := 0
	r.srv.Edit(func() { calls = r.srv.UsageCalls })
	if calls != 1 {
		t.Fatalf("%d calls while Retry-After was in force", calls)
	}
	r.now = r.now.Add(2 * time.Minute)
	r.set(func(a *mock.Account) { a.Status = 0 })
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
}

func TestManualDisableIsNeverReverted(t *testing.T) {
	r := newRig(t)
	r.cycle()
	if err := r.e.Disable(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	r.want(r.get(), storage.ManuallyDisabled, storage.OwnerUser, true)
	r.restart()
	r.now = r.now.Add(100 * time.Hour)
	r.want(r.cycle(), storage.ManuallyDisabled, storage.OwnerUser, true)
	r.patches(off)
}

func TestManualDisableDuringCooldownTakesOwnership(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 70 })
	r.cycle()
	if err := r.e.Disable(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	r.set(func(a *mock.Account) { a.Five = 0 })
	r.now = r.acc.FiveReset.Add(time.Hour)
	r.want(r.cycle(), storage.ManuallyDisabled, storage.OwnerUser, true)
	r.patches(off)
}

func TestExternalDisableIsNeverReverted(t *testing.T) {
	r := newRig(t)
	r.cycle()
	r.set(func(a *mock.Account) { a.Disabled = true })
	r.want(r.cycle(), storage.ExternallyDisabled, storage.OwnerExternal, true)
	r.want(r.cycle(), storage.ExternallyDisabled, storage.OwnerExternal, true)
	r.patches()
	r.set(func(a *mock.Account) { a.Disabled = false })
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
}

func TestAccountDisabledBeforeFirstRunIsExternal(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Disabled = true })
	r.want(r.cycle(), storage.ExternallyDisabled, storage.OwnerExternal, true)
}

func TestExternalEnableDuringCooldownIsRespectedUntilReset(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 70 })
	r.cycle()
	r.set(func(a *mock.Account) { a.Disabled = false })
	a := r.cycle()
	r.want(a, storage.Active, storage.OwnerNone, false)
	if !a.Override {
		t.Fatal("override expected")
	}
	r.cycle()
	r.patches(off)
	// The next window is enforced again.
	r.now = r.acc.FiveReset.Add(time.Minute)
	r.set(func(a *mock.Account) { a.FiveReset = r.now.Add(5 * time.Hour) })
	r.want(r.cycle(), storage.Cooldown5Hour, storage.OwnerManager, true)
}

func TestManualEnableOverLimitSuspendsEnforcement(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Seven = 95 })
	r.cycle()
	if err := r.e.Enable(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	a := r.cycle()
	r.want(a, storage.Active, storage.OwnerNone, false)
	if !a.OverrideUntil.Equal(r.acc.SevenReset) {
		t.Fatalf("%v", a.OverrideUntil)
	}
	// Falling below the limits ends the suspension early.
	r.set(func(a *mock.Account) { a.Seven = 5 })
	if a := r.cycle(); a.Override {
		t.Fatal("override must end")
	}
	r.set(func(a *mock.Account) { a.Seven = 95 })
	r.want(r.cycle(), storage.Cooldown7Day, storage.OwnerManager, true)
}

func TestAdopt(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Disabled, a.Five = true, 70 })
	r.cycle()
	if err := r.e.Adopt(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	r.want(r.cycle(), storage.Cooldown5Hour, storage.OwnerManager, true)
	r.set(func(a *mock.Account) { a.Five = 0 })
	r.now = r.acc.FiveReset.Add(time.Hour)
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
}

func TestRestartDuringCooldownWithResetWhileOffline(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 70 })
	r.cycle()
	r.restart()
	r.want(r.cycle(), storage.Cooldown5Hour, storage.OwnerManager, true)
	r.set(func(a *mock.Account) { a.Five = 2 })
	r.now = r.acc.FiveReset.Add(6 * time.Hour)
	r.restart()
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
	r.patches(off, on)
}

func TestInterruptedDisableIsRecovered(t *testing.T) {
	r := newRig(t)
	r.cycle()
	r.set(func(a *mock.Account) { a.Five = 70 })
	r.srv.Edit(func() { r.srv.DropPatch = true })
	if _, err := r.e.Cycle(t.Context()); err == nil {
		t.Fatal("expected an error")
	}
	if a := r.get(); a.PendingOp != storage.PendingDisable || a.State != storage.Active {
		t.Fatalf("intent must be on disk: %+v", a)
	}
	r.srv.Edit(func() { r.srv.DropPatch = false })
	r.restart()
	a := r.cycle()
	r.want(a, storage.Cooldown5Hour, storage.OwnerManager, true)
	if a.PendingOp != "" || !a.CooldownFiveReset.Equal(r.acc.FiveReset) {
		t.Fatalf("%+v", a)
	}
	r.patches(off)
}

func TestInterruptedDisableWithoutEvidenceNeedsTheUser(t *testing.T) {
	r := newRig(t)
	r.cycle()
	r.set(func(a *mock.Account) { a.Five = 70 })
	r.srv.Edit(func() { r.srv.FailPatch = true }) // 500: maybe applied, maybe not
	if _, err := r.e.Cycle(t.Context()); err == nil {
		t.Fatal("expected an error")
	}
	// Hours later somebody else disabled it.
	r.set(func(a *mock.Account) { a.Disabled, a.UpdatedAt, a.Five = true, r.now.Add(3*time.Hour), 0 })
	r.srv.Edit(func() { r.srv.FailPatch = false })
	r.now = r.now.Add(4 * time.Hour)
	r.want(r.cycle(), storage.ExternallyDisabled, storage.OwnerExternal, true)
	r.want(r.cycle(), storage.ExternallyDisabled, storage.OwnerExternal, true)
	r.patches()
}

func TestFailedDisableIsRetried(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 70 })
	r.srv.Edit(func() { r.srv.FailPatch = true })
	_, _ = r.e.Cycle(t.Context())
	r.srv.Edit(func() { r.srv.FailPatch = false })
	r.want(r.cycle(), storage.Cooldown5Hour, storage.OwnerManager, true)
}

func TestInterruptedEnableIsRecovered(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 70 })
	r.cycle()
	r.set(func(a *mock.Account) { a.Five = 0 })
	r.now = r.acc.FiveReset.Add(time.Hour)
	r.srv.Edit(func() { r.srv.DropPatch = true })
	_, _ = r.e.Cycle(t.Context())
	r.srv.Edit(func() { r.srv.DropPatch = false })
	r.restart()
	a := r.cycle()
	r.want(a, storage.Active, storage.OwnerNone, false)
	if a.Override {
		t.Fatal("our own enable is not an override")
	}
}

func TestMonitorOnlyNeverChangesAccounts(t *testing.T) {
	r := newRig(t)
	r.cfg.MonitorOnly = true
	r.set(func(a *mock.Account) { a.Five = 99 })
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
	r.cfg.MonitorOnly = false
	r.cycle()
	r.cfg.MonitorOnly = true
	r.set(func(a *mock.Account) { a.Five = 0 })
	r.now = r.acc.FiveReset.Add(time.Hour)
	r.want(r.cycle(), storage.Cooldown5Hour, storage.OwnerManager, true)
	r.patches(off)
}

func TestMonitoringOffReleasesOwnCooldownAndStopsQueries(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 99 })
	r.cycle()
	no := false
	if err := r.db.SaveOverrides(t.Context(), id, storage.Overrides{Monitor: &no}); err != nil {
		t.Fatal(err)
	}
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
	calls := 0
	r.srv.Edit(func() { calls = r.srv.UsageCalls })
	if calls != 1 {
		t.Fatalf("%d usage calls", calls)
	}
}

func TestThresholdChangeAndOverridesApplyLive(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 55 })
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
	fifty := 50.0
	if err := r.db.SaveOverrides(t.Context(), id, storage.Overrides{FiveThreshold: &fifty}); err != nil {
		t.Fatal(err)
	}
	a := r.cycle()
	r.want(a, storage.Cooldown5Hour, storage.OwnerManager, true)
	if a.Overrides.FiveThreshold == nil {
		t.Fatal("saving state must not erase the settings")
	}
	if err := r.db.SaveOverrides(t.Context(), id, storage.Overrides{}); err != nil {
		t.Fatal(err)
	}
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
}

func TestSignInRequiredBlocksReactivation(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 99 })
	r.cycle()
	r.set(func(a *mock.Account) { a.Five, a.SignIn = 0, true })
	r.now = r.acc.FiveReset.Add(time.Hour)
	r.want(r.cycle(), storage.Cooldown5Hour, storage.OwnerManager, true)
}

func TestMissingResetTimestamp(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five, a.FiveReset = 80, time.Time{} })
	a := r.cycle()
	r.want(a, storage.Cooldown5Hour, storage.OwnerManager, true)
	if !a.CooldownFiveReset.IsZero() {
		t.Fatal("no reset time may be invented")
	}
	r.set(func(a *mock.Account) { a.Five = 3 })
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
}

func TestDisabledElsewhereBetweenReadAndWrite(t *testing.T) {
	r := newRig(t)
	r.cycle()
	r.set(func(a *mock.Account) { a.Five = 70 })
	// The usage call is the last step before the engine decides.
	r.e.API = hook{r.client, func() { r.set(func(a *mock.Account) { a.Disabled = true }) }}
	r.want(r.cycle(), storage.ExternallyDisabled, storage.OwnerExternal, true)
	r.patches()
}

func TestSnapshotsSkipUnchangedReadings(t *testing.T) {
	r := newRig(t)
	for range 5 {
		r.cycle()
		r.now = r.now.Add(3 * time.Minute)
	}
	count := func() int {
		s, err := r.db.Snapshots(t.Context(), storage.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		return len(s)
	}
	if n := count(); n != 1 {
		t.Fatalf("%d rows for unchanged usage", n)
	}
	r.set(func(a *mock.Account) { a.Five = 11 })
	r.cycle()
	r.now = r.now.Add(31 * time.Minute)
	r.cycle()
	if n := count(); n != 3 {
		t.Fatalf("%d rows, want change + heartbeat", n)
	}
}

func TestLastReadingIsEnforcedWhileRateLimited(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 53 })
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
	r.set(func(a *mock.Account) { a.Status, a.RetryAfter = 429, "600" })
	r.want(r.cycle(), storage.Unknown, storage.OwnerNone, false) // 53 % is below the limit of 60 %

	r.cfg.FiveHour.Threshold = 53 // lowered while no reading is possible
	r.want(r.cycle(), storage.Cooldown5Hour, storage.OwnerManager, true)
	r.patches(off)

	// Without a successful reading nothing is reactivated.
	r.now = r.acc.FiveReset.Add(time.Hour)
	r.want(r.cycle(), storage.Cooldown5Hour, storage.OwnerManager, true)
	r.set(func(a *mock.Account) { a.Status, a.Five, a.FiveReset = 0, 0, time.Time{} })
	r.now = r.now.Add(11 * time.Minute) // the last 429 asked for a pause of 10
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
}

func TestLastReadingAfterRestart(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 55 })
	r.cycle()
	r.restart()
	r.cfg.FiveHour.Threshold = 53
	r.set(func(a *mock.Account) { a.Status = 429 })
	r.want(r.cycle(), storage.Cooldown5Hour, storage.OwnerManager, true)
}

func TestLastReadingExpiresWithItsWindow(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 55 })
	r.cycle()
	r.cfg.FiveHour.Threshold = 53
	r.now = r.acc.FiveReset.Add(time.Second)
	r.set(func(a *mock.Account) { a.Status = 429 })
	r.want(r.cycle(), storage.Unknown, storage.OwnerNone, false)
	r.patches()
}

func TestLastReadingRespectsUserAndMonitorOnly(t *testing.T) {
	r := newRig(t)
	r.set(func(a *mock.Account) { a.Five = 65 })
	r.cycle()
	if err := r.e.Enable(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	r.set(func(a *mock.Account) { a.Status = 429 })
	r.cycle()
	r.want(r.cycle(), storage.Active, storage.OwnerNone, false)
	r.patches(off, on)

	r = newRig(t)
	r.cfg.MonitorOnly = true
	r.set(func(a *mock.Account) { a.Five = 65 })
	r.cycle()
	r.set(func(a *mock.Account) { a.Status = 429 })
	r.cycle()
	r.cycle()
	r.patches()
}
