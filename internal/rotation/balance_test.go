package rotation

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"cpa-quota-manager/internal/config"
	"cpa-quota-manager/internal/storage"
	"cpa-quota-manager/tests/mock"
)

func TestRank(t *testing.T) {
	c := func(id string, seven, five float64) candidate {
		return candidate{id: id, eligible: true, five: &five, seven: &seven}
	}
	out := func(x candidate) candidate { x.eligible = false; return x }
	stale := func(x candidate) candidate { x.stale = true; return x }
	unknown := func(id string) candidate { return candidate{id: id, eligible: true} }
	for name, x := range map[string]struct {
		main string
		list []candidate
		want string
	}{
		"first choice is the lowest":     {"", []candidate{c("a", 40, 0), c("b", 11, 0), c("c", 14, 0)}, "b c a"},
		"below the gap":                  {"a", []candidate{c("a", 13, 0), c("b", 12, 0)}, "a b"},
		"at the gap":                     {"a", []candidate{c("a", 14, 0), c("b", 12, 0)}, "b a"},
		"tie goes to lower 5-hour usage": {"a", []candidate{c("a", 16, 0), c("b", 14, 9), c("c", 14, 3)}, "c b a"},
		"full tie goes to the id":        {"", []candidate{c("b", 14, 3), c("a", 14, 3)}, "a b"},
		"main is out":                    {"a", []candidate{out(c("a", 5, 0)), c("b", 20, 0), c("c", 19, 0)}, "c b a"},
		"another account was reset":      {"a", []candidate{c("a", 14, 0), c("b", 0, 0), c("c", 13, 0)}, "b c a"},
		"main was reset":                 {"a", []candidate{c("a", 0, 0), c("b", 12, 0)}, "a b"},
		"unknown after known":            {"", []candidate{unknown("a"), c("b", 70, 0), out(c("c", 1, 0))}, "b a c"},
		"unknown main yields":            {"a", []candidate{unknown("a"), c("b", 70, 0)}, "b a"},
		"unknown main without a rival":   {"b", []candidate{unknown("a"), unknown("b"), out(c("c", 1, 0))}, "b a c"},
		"stale main yields":              {"a", []candidate{stale(c("a", 5, 0)), c("b", 70, 0)}, "b a"},
		"stale after fresh":              {"b", []candidate{unknown("d"), stale(c("a", 5, 0)), c("b", 70, 0)}, "b a d"},
		"everything is stale":            {"a", []candidate{stale(c("a", 13, 0)), stale(c("b", 12, 0)), stale(c("c", 11.5, 0))}, "a c b"},
		"main is gone":                   {"x", []candidate{c("a", 9, 0), c("b", 8, 0)}, "b a"},
		"nobody is eligible":             {"a", []candidate{out(c("a", 9, 0)), out(c("b", 8, 0))}, ""},
		"no accounts":                    {"", nil, ""},
	} {
		if got := strings.Join(rank(x.list, x.main, 2), " "); got != x.want {
			t.Errorf("%s: got %q, want %q", name, got, x.want)
		}
	}
}

// fleet is a rig with the accounts a, b and c at 40, 12 and 14 % of 7 days.
type fleet struct {
	*rig
	bal  config.Balance
	accs map[string]*mock.Account
}

func full(short string) string { return "claude-" + short + "@example.com.json" }

func (f *fleet) restart() {
	f.rig.restart()
	f.e.Balance = func() config.Balance { return f.bal }
}

func newFleet(t *testing.T, priorities ...int) *fleet {
	f := &fleet{rig: newRig(t), bal: config.Balance{Enabled: true, MinGap: 2}}
	f.acc.Seven = 40
	f.accs = map[string]*mock.Account{"a": f.acc}
	for n, seven := range map[string]float64{"b": 12, "c": 14} {
		x := *f.acc
		x.ID, x.Index, x.Email, x.Seven = full(n), n+"1", n+"@example.com", seven
		f.accs[n] = &x
	}
	for i, p := range priorities {
		f.accs[string(rune('a'+i))].Priority = p
	}
	f.srv.Add(f.accs["b"], f.accs["c"])
	f.restart()
	return f
}

func (f *fleet) run() error {
	_, err := f.e.Cycle(f.t.Context())
	return err
}

// order runs a cycle and checks the priorities of all accounts, e.g. "a=1 b=3 c=2".
func (f *fleet) order(want string) {
	f.t.Helper()
	if err := f.run(); err != nil {
		f.t.Fatal(err)
	}
	f.priorities(want)
}

func (f *fleet) priorities(want string) {
	f.t.Helper()
	var got []string
	f.srv.Edit(func() {
		for n, a := range f.accs {
			got = append(got, fmt.Sprintf("%s=%d", n, a.Priority))
		}
	})
	slices.Sort(got)
	if s := strings.Join(got, " "); s != want {
		f.t.Fatalf("priorities %q, want %q", s, want)
	}
}

func (f *fleet) edit(short string, change func(*mock.Account)) {
	f.srv.Edit(func() { change(f.accs[short]) })
}

func (f *fleet) main(want string) {
	f.t.Helper()
	got, _, err := f.e.BalanceState(f.t.Context())
	if want != "" {
		want = full(want)
	}
	if err != nil || got != want {
		f.t.Fatalf("main %q (%v), want %q", got, err, want)
	}
}

func (f *fleet) writes() (n int) {
	f.srv.Edit(func() { n = len(f.srv.Priorities) })
	return n
}

func (f *fleet) events(kind string) (out []string) {
	f.t.Helper()
	list, err := f.db.Events(f.t.Context(), storage.Filter{Limit: 100})
	if err != nil {
		f.t.Fatal(err)
	}
	for _, e := range list {
		if e.Kind == kind {
			out = append(out, e.Message)
		}
	}
	return out
}

func TestBalanceSwitchesAndRestores(t *testing.T) {
	f := newFleet(t, -5, 100, 0)
	f.order("a=101 b=103 c=102")
	f.main("b")
	f.edit("b", func(a *mock.Account) { a.Seven = 15 })
	f.order("a=101 b=103 c=102")
	f.edit("b", func(a *mock.Account) { a.Seven = 16 })
	f.order("a=101 b=102 c=103")
	f.main("c")
	if ev := f.events("balance.switched"); len(ev) != 2 || !strings.Contains(ev[0], "16%") || !strings.Contains(ev[0], "14%") {
		t.Fatalf("events %q", ev)
	}
	f.bal.Enabled = false
	f.order("a=-5 b=100 c=0")
	f.main("")
	n := f.writes()
	f.order("a=-5 b=100 c=0")
	if f.writes() != n || len(f.events("balance.restored")) != 1 {
		t.Fatal("restored more than once")
	}
}

func TestBalanceOffNeverWrites(t *testing.T) {
	f := newFleet(t, 0, 0, 4)
	f.bal.Enabled = false
	f.order("a=0 b=0 c=4")
	if f.writes() != 0 {
		t.Fatal("wrote while switched off")
	}
}

func TestBalanceIdleWritesNothing(t *testing.T) {
	f := newFleet(t)
	f.order("a=1 b=3 c=2")
	n := f.writes()
	f.order("a=1 b=3 c=2")
	if f.writes() != n || len(f.events("balance.switched")) != 1 {
		t.Fatalf("%d writes, then %d", n, f.writes())
	}
	// A change made elsewhere is put right, without a new switch.
	f.edit("a", func(a *mock.Account) { a.Priority = 9 })
	f.order("a=1 b=3 c=2")
	if f.writes() != n+1 || len(f.events("balance.switched")) != 1 {
		t.Fatal("a foreign priority was not simply overwritten")
	}
}

func TestBalanceLeavesCooldown(t *testing.T) {
	f := newFleet(t)
	f.order("a=1 b=3 c=2")
	f.edit("b", func(a *mock.Account) { a.Five = 60 })
	f.order("a=2 b=1 c=3")
	f.main("c")
}

func TestBalanceAllCoolingDown(t *testing.T) {
	f := newFleet(t)
	f.order("a=1 b=3 c=2")
	n := f.writes()
	for _, s := range []string{"a", "b", "c"} {
		f.edit(s, func(a *mock.Account) { a.Five = 99 })
	}
	f.order("a=1 b=3 c=2")
	if f.writes() != n {
		t.Fatal("priorities changed although no account is available")
	}
}

func TestBalanceNewAccount(t *testing.T) {
	f := newFleet(t)
	f.order("a=1 b=3 c=2")
	d := *f.accs["b"]
	d.ID, d.Index, d.Email, d.Seven, d.Priority = full("d"), "d1", "d@example.com", 0, 8
	f.srv.Edit(func() { f.accs["d"] = &d })
	f.srv.Add(&d)
	f.order("a=9 b=11 c=10 d=12")
	f.bal.Enabled = false
	f.order("a=0 b=0 c=0 d=8")
}

func TestBalanceOffOnKeepsOriginals(t *testing.T) {
	f := newFleet(t, 5, 6, 7)
	f.order("a=8 b=10 c=9")
	f.bal.Enabled = false
	f.srv.Edit(func() { f.srv.FailPriority = true })
	if f.run() == nil {
		t.Fatal("a failed restore must be reported")
	}
	f.bal.Enabled = true
	f.srv.Edit(func() { f.srv.FailPriority = false })
	f.order("a=8 b=10 c=9")
	f.bal.Enabled = false
	f.order("a=5 b=6 c=7")
}

func TestBalanceSurvivesRestart(t *testing.T) {
	f := newFleet(t, 5, 6, 7)
	f.order("a=8 b=10 c=9")
	f.edit("b", func(a *mock.Account) { a.Seven = 15 })
	f.restart()
	f.order("a=8 b=10 c=9") // still below the gap, so b stays in use
	f.bal.Enabled = false
	f.restart()
	f.order("a=5 b=6 c=7")
}

func TestBalanceFailureDoesNotStopEnforcement(t *testing.T) {
	f := newFleet(t, 5, 6, 7)
	f.srv.Edit(func() { f.srv.FailPriority = true })
	f.edit("a", func(a *mock.Account) { a.Seven = 90 })
	if f.run() == nil {
		t.Fatal("the failure must be reported")
	}
	f.want(f.get(), storage.Cooldown7Day, storage.OwnerManager, true)
	f.main("")
	f.priorities("a=5 b=6 c=7")
	f.srv.Edit(func() { f.srv.FailPriority = false })
	f.order("a=8 b=10 c=9")
	f.bal.Enabled = false
	f.order("a=5 b=6 c=7")
}

func TestBalanceMonitorOnly(t *testing.T) {
	f := newFleet(t, 5, 6, 7)
	f.cfg.MonitorOnly = true
	f.order("a=5 b=6 c=7")
	f.cfg.MonitorOnly = false
	f.order("a=8 b=10 c=9")
	f.cfg.MonitorOnly, f.bal.Enabled = true, false
	f.order("a=8 b=10 c=9")
	f.cfg.MonitorOnly = false
	f.order("a=5 b=6 c=7")
	f.e.Observe, f.bal.Enabled = true, true
	f.order("a=5 b=6 c=7")
}

func TestBalanceUsesLastReading(t *testing.T) {
	f := newFleet(t)
	f.order("a=1 b=3 c=2")
	for _, s := range []string{"a", "b", "c"} {
		f.edit(s, func(a *mock.Account) { a.Status = 502 })
	}
	n := f.writes()
	_ = f.run()
	f.now = f.now.Add(3 * time.Minute)
	_ = f.run()
	f.priorities("a=1 b=3 c=2")
	if f.writes() != n {
		t.Fatal("a failed reading changed the order")
	}
	var known []string
	list, err := f.db.Accounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		known = append(known, fmt.Sprint(*a.SevenUtil))
	}
	if !reflect.DeepEqual(known, []string{"40", "12", "14"}) {
		t.Fatalf("last readings %v", known)
	}
}

func TestBalanceUnmonitoredAccountComesLast(t *testing.T) {
	f := newFleet(t)
	f.order("a=1 b=3 c=2")
	off := false
	if err := f.db.SaveOverrides(t.Context(), full("b"), storage.Overrides{Monitor: &off}); err != nil {
		t.Fatal(err)
	}
	f.order("a=2 b=1 c=3")
}

// An account whose usage cannot be read any more must not keep the first place
// with an old low number: nothing would stop it at its limit.
func TestBalanceLeavesAccountWithoutReadings(t *testing.T) {
	f := newFleet(t)
	f.order("a=1 b=3 c=2")
	f.edit("b", func(a *mock.Account) { a.Status = 500 })
	f.now = f.now.Add(14 * time.Minute)
	_ = f.run()
	f.main("b")
	f.now = f.now.Add(2 * time.Minute)
	_ = f.run()
	f.main("c")
	f.priorities("a=2 b=1 c=3")
	f.edit("b", func(a *mock.Account) { a.Status = 0 })
	f.order("a=1 b=3 c=2")
}

// Credentials that Quota Manager does not manage, such as a paid API key kept
// as a fallback, must not move ahead of the Claude accounts.
func TestBalanceStaysAboveOtherCredentials(t *testing.T) {
	f := newFleet(t, 100, 100, 100)
	key := &mock.Account{ID: "claude-key", Index: "k", Provider: "claude", Type: "api_key", Priority: 50}
	f.srv.Add(key)
	f.order("a=101 b=103 c=102")
	f.srv.Edit(func() {
		if key.Priority != 50 {
			t.Error("a foreign credential was changed")
		}
	})
}
