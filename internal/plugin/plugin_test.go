package plugin

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"cpa-quota-manager/internal/app"
	"cpa-quota-manager/internal/config"
	"cpa-quota-manager/internal/storage"
	"cpa-quota-manager/internal/usage"
	"cpa-quota-manager/tests/mock"
)

const over, under = "claude-over@example.com.json", "claude-under@example.com.json"

type rig struct {
	t    *testing.T
	cfg  *config.Manager
	srv  *mock.Server
	http *httptest.Server
	over *mock.Account

	mu   sync.Mutex
	logs []string
}

func newRig(t *testing.T) *rig {
	reset := time.Now().Add(time.Hour)
	r := &rig{t: t, over: &mock.Account{ID: over, Index: "o", Five: 90, Seven: 10, FiveReset: reset, SevenReset: reset.Add(72 * time.Hour)}}
	r.srv = mock.New("test-key", r.over, &mock.Account{ID: under, Index: "u", Five: 10, Seven: 10, FiveReset: reset, SevenReset: reset.Add(72 * time.Hour)})
	r.http = httptest.NewServer(r.srv)
	t.Cleanup(r.http.Close)
	var err error
	if r.cfg, err = config.Open(filepath.Join(t.TempDir(), "config.json")); err != nil {
		t.Fatal(err)
	}
	if err := r.cfg.Update(func(c *config.Config) error {
		c.CLIProxy.BaseURL, c.Quota.RetryCount = r.http.URL, 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.cfg.SetManagementKey("test-key"); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) load() *Plugin {
	p := New(func(level, msg string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.logs = append(r.logs, level+" "+msg)
	})
	r.t.Cleanup(p.Stop)
	r.register(p, schema)
	return p
}

type answer struct {
	OK     bool
	Result struct {
		Handled           bool
		ExcludeCandidates []string `json:"exclude_candidates"`
	}
	Error struct{ Code, Message string }
}

func call(t *testing.T, p *Plugin, method string, in any) answer {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out answer
	if err := json.Unmarshal(p.Call(method, raw), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (r *rig) register(p *Plugin, version int) {
	r.t.Helper()
	yaml, _ := json.Marshal(r.cfg.Path()) // a JSON string is a YAML string
	a := call(r.t, p, "plugin.register", map[string]any{"schema_version": version, "config_yaml": []byte("enabled: true\npriority: 1\nconfig_file: " + string(yaml) + "\n")})
	if !a.OK {
		r.t.Fatal(a.Error.Message)
	}
}

func (r *rig) skipped(p *Plugin) string {
	a := call(r.t, p, MethodPick, nil)
	if !a.OK || a.Result.Handled {
		r.t.Fatalf("CLIProxyAPI must make the choice itself: %+v", a)
	}
	return strings.Join(a.Result.ExcludeCandidates, ",")
}

func (r *rig) eventually(what string, f func() bool) {
	r.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if f() {
			return
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.t.Fatalf("timeout: %s; log: %q", what, r.logs)
}

func (r *rig) patches() (out []string) {
	r.srv.Edit(func() { out = slices.Clone(r.srv.Patches) })
	return out
}

func (r *rig) account(id string) storage.Account {
	r.t.Helper()
	db, err := storage.Open(r.cfg.DatabasePath())
	if err != nil {
		r.t.Fatal(err)
	}
	defer db.Close()
	a, err := db.Account(r.t.Context(), id)
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

// standalone runs the ordinary program until the returned function is called.
func (r *rig) standalone() (stop func()) {
	r.t.Helper()
	release, free, err := app.Lock(r.cfg)
	if err != nil || !free {
		r.t.Fatal("lock", free, err)
	}
	a, err := app.Open(r.cfg, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, app.Options{}) }()
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			r.t.Error(err)
		}
		a.Close()
		release()
	})
	r.t.Cleanup(stop)
	return stop
}

func TestSkipsAndReleases(t *testing.T) {
	r := newRig(t)
	p := r.load()
	r.eventually("account over its limit is skipped", func() bool { return r.skipped(p) == over })

	remote, err := app.Connect(r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := remote.Status(); err != nil || !s.Plugin || s.Accounts.Cooldown != 1 || s.Accounts.Active != 1 {
		t.Fatalf("status %+v %v", s, err)
	}
	if err := remote.Stop(); err == nil || !strings.Contains(err.Error(), "plugin") {
		t.Fatalf("`stop` must explain that the plugin ends with CLIProxyAPI: %v", err)
	}
	if err := remote.AccountAction(under, "disable"); err != nil || r.skipped(p) != over+","+under {
		t.Fatalf("manual disable: %v, skipped %s", err, r.skipped(p))
	}
	if err := remote.AccountAction(under, "enable"); err != nil || r.skipped(p) != over {
		t.Fatalf("manual enable: %v, skipped %s", err, r.skipped(p))
	}

	r.srv.Edit(func() { r.over.Five, r.over.FiveReset = 3, time.Now().Add(5*time.Hour) })
	if err := remote.Poll(); err != nil {
		t.Fatal(err)
	}
	r.eventually("account returns after its reset", func() bool { return r.skipped(p) == "" })
	if got := r.patches(); len(got) != 0 {
		t.Fatalf("the plugin must not change accounts in CLIProxyAPI: %v", got)
	}
}

func TestRestartKeepsSkipping(t *testing.T) {
	r := newRig(t)
	p := r.load()
	r.eventually("skipped", func() bool { return r.skipped(p) == over && r.account(over).State == storage.Cooldown5Hour })
	if a := call(t, p, "plugin.shutdown", nil); !a.OK {
		t.Fatal(a.Error)
	}
	if _, err := app.Connect(r.cfg); err == nil {
		t.Fatal("still running after shutdown")
	}
	// CLIProxyAPI loads plugins before it answers any request.
	r.http.Close()
	next := r.load()
	if got := r.skipped(next); got != over {
		t.Fatalf("the first request after a restart could use the account; skipped %q", got)
	}
	if a := r.account(over); a.State != storage.Cooldown5Hour || a.Owner != storage.OwnerManager {
		t.Fatalf("state %s, owner %s", a.State, a.Owner)
	}
	// The same library can be switched on again.
	next.Stop()
	r.register(next, schema)
	r.eventually("running again", func() bool { _, err := app.Connect(r.cfg); return err == nil })
}

func TestSwitchingBetweenPluginAndStandalone(t *testing.T) {
	r := newRig(t)
	p := r.load()
	r.eventually("skipped", func() bool { return r.skipped(p) == over && r.account(over).State == storage.Cooldown5Hour })
	p.Stop()

	// Nothing skips the account now, so the standalone program disables it.
	stop := r.standalone()
	r.eventually("taken over", func() bool { return slices.Equal(r.patches(), []string{over + "=true"}) })
	r.eventually("checked", func() bool { return r.account(under).State == storage.Active })
	if a := r.account(over); a.State != storage.Cooldown5Hour || a.Override {
		t.Fatalf("cooldown was lost: %+v", a)
	}

	// The plugin waits for the other instance and then continues.
	p = r.load()
	if got := r.skipped(p); got != "" {
		t.Fatalf("a waiting plugin skipped %q", got)
	}
	stop()
	r.eventually("plugin takes over", func() bool { _, err := app.Connect(r.cfg); return err == nil })
	r.srv.Edit(func() { r.over.Five, r.over.FiveReset = 3, time.Now().Add(5*time.Hour) })
	r.eventually("the really disabled account is enabled again", func() bool {
		if remote, err := app.Connect(r.cfg); err == nil {
			_ = remote.Poll()
		}
		return slices.Equal(r.patches(), []string{over + "=true", over + "=false"})
	})
}

func TestCountsTokens(t *testing.T) {
	r := newRig(t)
	p := New(func(string, string) {})
	t.Cleanup(p.Stop)
	send := func(provider string) {
		t.Helper()
		if a := call(t, p, "usage.handle", map[string]any{
			"Provider": provider, "Model": "claude-opus-5-6", "AuthID": under, "RequestedAt": time.Now(),
			"Detail": map[string]int{"InputTokens": 1_000_000, "OutputTokens": 100_000},
		}); !a.OK {
			t.Fatal(a.Error)
		}
	}
	total := func() usage.Total {
		remote, err := app.Connect(r.cfg)
		if err != nil {
			return usage.Total{}
		}
		s, err := remote.Status()
		if err != nil {
			return usage.Total{}
		}
		return s.Usage
	}

	send("claude") // CLIProxyAPI is already serving while the engine starts
	r.register(p, schema)
	send("claude")
	send("codex")
	r.eventually("both Claude requests are stored", func() bool { return total().Requests == 2 })
	if got := total(); got.Tokens != 2_200_000 || got.Cost != 12 {
		t.Fatalf("%+v", got)
	}

	p.Stop()
	send("claude") // the last request ends after the engine
	r.register(p, schema)
	r.eventually("the late request is stored too", func() bool { return total().Requests == 3 })

	if a := call(t, p, "usage.handle", "nonsense"); a.OK {
		t.Error("a broken record was accepted")
	}
	raw, _ := json.Marshal(registration())
	if !strings.Contains(string(raw), `"usage_plugin":true`) {
		t.Errorf("CLIProxyAPI is not asked for usage records: %s", raw)
	}
}

// The last records arrive right before CLIProxyAPI ends the plugin.
func TestStoresTokensOnShutdown(t *testing.T) {
	r := newRig(t)
	p := r.load()
	r.eventually("running", func() bool { _, err := app.Connect(r.cfg); return err == nil })
	for range 50 {
		call(t, p, "usage.handle", map[string]any{"Provider": "claude", "Model": "claude-opus-5-6", "AuthID": under, "Detail": map[string]int{"InputTokens": 1}})
	}
	p.Stop()
	db, err := storage.Open(r.cfg.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Usage(t.Context(), storage.Filter{})
	if got := usage.Sum(rows); err != nil || got.Requests != 50 {
		t.Fatalf("%d of 50 requests stored, %v", got.Requests, err)
	}
}

func TestRejectsBadMessages(t *testing.T) {
	p := New(func(string, string) {})
	t.Cleanup(p.Stop)
	for name, c := range map[string]struct {
		method, body, want string
	}{
		"unknown method": {"no.such", "{}", "unknown method"},
		"not JSON":       {"plugin.register", "x", "read the plugin configuration"},
		"old host":       {"plugin.register", `{"schema_version":9}`, "too old"},
		"bad YAML":       {"plugin.register", `{"schema_version":16,"config_yaml":"Wzo="}`, "read the plugin configuration"},
		"relative path":  {"plugin.register", `{"schema_version":16,"config_yaml":"Y29uZmlnX2ZpbGU6IGEuanNvbg=="}`, "full path"},
	} {
		var a answer
		if err := json.Unmarshal(p.Call(c.method, []byte(c.body)), &a); err != nil || a.OK || !strings.Contains(a.Error.Message, c.want) {
			t.Errorf("%s: %+v %v", name, a, err)
		}
	}
	if p.stop != nil {
		t.Error("the engine was started by a rejected message")
	}
}

func TestBalanceInPlugin(t *testing.T) {
	r := newRig(t)
	if err := r.cfg.SetPath("balance.enabled", "true"); err != nil {
		t.Fatal(err)
	}
	p := r.load()
	r.eventually("ordered", func() bool {
		var got []string
		r.srv.Edit(func() { got = slices.Clone(r.srv.Priorities) })
		return slices.Equal(got, []string{under + "=2", over + "=1"})
	})
	if r.skipped(p) != over || len(r.patches()) != 0 {
		t.Fatalf("skipped %q, patches %v", r.skipped(p), r.patches())
	}
}
