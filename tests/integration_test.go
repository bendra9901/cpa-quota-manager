// Package tests runs the complete engine against a mock Management API.
package tests

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"cpa-quota-manager/internal/app"
	"cpa-quota-manager/internal/config"
	"cpa-quota-manager/internal/storage"
	"cpa-quota-manager/internal/web"
	"cpa-quota-manager/tests/mock"
)

const secret = "integration-management-secret"

type env struct {
	t    *testing.T
	cfg  *config.Manager
	srv  *mock.Server
	accs []*mock.Account
	http *httptest.Server
	app  *app.App
	stop func()
}

func freePort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func newEnv(t *testing.T) *env {
	e := &env{t: t}
	reset := time.Now().Add(time.Hour)
	for _, n := range []string{"a", "b", "c", "d"} {
		e.accs = append(e.accs, &mock.Account{ID: "claude-" + n + "@example.com.json", Index: n, Email: n + "@example.com", Five: 10, Seven: 10, FiveReset: reset, SevenReset: reset.Add(72 * time.Hour)})
	}
	e.srv = mock.New(secret, e.accs...)
	e.http = httptest.NewServer(e.srv)
	t.Cleanup(e.http.Close)
	var err error
	if e.cfg, err = config.Open(filepath.Join(t.TempDir(), "config.json")); err != nil {
		t.Fatal(err)
	}
	if err = e.cfg.Update(func(c *config.Config) error {
		c.CLIProxy.BaseURL, c.Quota.RetryCount, c.Dashboard.Port = e.http.URL, 0, freePort(t)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = e.cfg.SetManagementKey(secret); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) start(opt app.Options) *app.Remote {
	e.t.Helper()
	release, ok, err := app.Lock(e.cfg)
	if err != nil || !ok {
		e.t.Fatal("lock", ok, err)
	}
	a, err := app.Open(e.cfg, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	a.DashboardHandler = web.Handler
	a.Sched.WakeGap, a.Sched.ChangeGap = 0, 0
	e.app = a
	done := make(chan error, 1)
	go func() { done <- a.Run(context.Background(), opt) }()
	stopped := false
	e.stop = func() {
		if stopped {
			return
		}
		stopped = true
		a.Stop()
		select {
		case err := <-done:
			if err != nil {
				e.t.Error(err)
			}
		case <-time.After(20 * time.Second):
			e.t.Error("shutdown hangs")
		}
		a.Close()
		release()
	}
	e.t.Cleanup(e.stop)
	var r *app.Remote
	e.eventually("engine ready", func() bool {
		r, err = app.Connect(e.cfg)
		return err == nil
	})
	return r
}

func (e *env) eventually(what string, f func() bool) {
	e.t.Helper()
	for end := time.Now().Add(12 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if f() {
			return
		}
	}
	e.t.Fatal("timeout: " + what)
}

func (e *env) state(i int) storage.State {
	a, err := e.app.DB.Account(context.Background(), e.accs[i].ID)
	if err != nil {
		return ""
	}
	return a.State
}

func (e *env) edit(i int, f func(*mock.Account)) { e.srv.Edit(func() { f(e.accs[i]) }) }

func TestFullLifecycle(t *testing.T) {
	e := newEnv(t)
	e.srv.Delay = 40 * time.Millisecond
	e.edit(1, func(a *mock.Account) { a.Seven = 91 })
	r := e.start(app.Options{})
	e.eventually("first cycle", func() bool {
		// The accounts are stored shortly before the cycle ends.
		s, err := r.Status()
		return err == nil && s.Sync.Connected && e.state(0) == storage.Active && e.state(1) == storage.Cooldown7Day
	})
	e.srv.Edit(func() {
		if e.srv.MaxFlight > 2 {
			t.Errorf("%d simultaneous quota requests, limit is 2", e.srv.MaxFlight)
		}
	})
	s, err := r.Status()
	if err != nil || !s.Running || !s.Sync.Connected || s.ProxyAPI != "v8" || s.Accounts != (app.Counts{Total: 4, Active: 3, Cooldown: 1}) || s.DashboardURL != "" {
		t.Fatalf("%+v %v", s, err)
	}
	if _, ok, _ := app.Lock(e.cfg); ok {
		t.Fatal("a second engine must be refused")
	}

	// A threshold change applies without a restart.
	e.edit(0, func(a *mock.Account) { a.Five = 50 })
	if err := e.cfg.SetPath("quota.five_hour.threshold", "45"); err != nil {
		t.Fatal(err)
	}
	e.eventually("live threshold", func() bool { return e.state(0) == storage.Cooldown5Hour })

	if err := r.AccountAction(e.accs[2].ID, "disable"); err != nil || e.state(2) != storage.ManuallyDisabled {
		t.Fatal(err, e.state(2))
	}
	if err := r.AccountAction("nope", "disable"); err == nil {
		t.Fatal("unknown account accepted")
	}

	// Restart: everything is remembered, nothing is touched on the way out.
	e.stop()
	if _, err := app.Connect(e.cfg); err != app.ErrNotRunning {
		t.Fatal(err)
	}
	e.edit(0, func(a *mock.Account) { a.Five = 0; a.FiveReset = time.Time{} })
	e.edit(2, func(a *mock.Account) { a.Five = 0 })
	e.start(app.Options{})
	e.eventually("reactivation after restart", func() bool { return e.state(0) == storage.Active })
	if e.state(1) != storage.Cooldown7Day || e.state(2) != storage.ManuallyDisabled {
		t.Fatal(e.state(1), e.state(2))
	}
	e.stop()

	// No secret in any file that was written.
	_ = filepath.WalkDir(e.cfg.Dir(), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			raw, _ := os.ReadFile(p)
			if strings.Contains(string(raw), secret) {
				t.Errorf("%s contains the management key", p)
			}
		}
		return nil
	})
}

func TestReconnect(t *testing.T) {
	e := newEnv(t)
	addr := e.http.Listener.Addr().String()
	e.http.Close()
	r := e.start(app.Options{})
	e.eventually("offline noticed", func() bool { s, _ := r.Status(); return !s.Sync.Connected && s.Sync.LastError != "" })
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skip("port was taken:", err)
	}
	again := &http.Server{Handler: e.srv}
	go again.Serve(ln)
	defer again.Close()
	e.eventually("reconnected", func() bool { s, _ := r.Status(); return s.Sync.Connected })
}

func TestMonitorOnlyOption(t *testing.T) {
	e := newEnv(t)
	e.edit(0, func(a *mock.Account) { a.Five = 99 })
	r := e.start(app.Options{MonitorOnly: true})
	e.eventually("cycle", func() bool { return e.state(0) == storage.Active })
	if s, _ := r.Status(); !s.MonitorOnly {
		t.Fatal("status must say so")
	}
	e.srv.Edit(func() {
		if len(e.srv.Patches) != 0 {
			t.Fatal(e.srv.Patches)
		}
	})
}

func TestDashboard(t *testing.T) {
	e := newEnv(t)
	e.edit(0, func(a *mock.Account) { a.Email = `<script>x</script>@example.com` })
	r := e.start(app.Options{})
	e.eventually("cycle", func() bool { return e.state(3) == storage.Active })
	link, err := r.StartDashboard()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(link)
	base := "http://" + u.Host
	jar, _ := cookiejar.New(nil)
	// Browsers resolve *.localhost themselves; Go needs help.
	dial := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, "127.0.0.1:"+u.Port())
	}}
	c := &http.Client{Jar: jar, Timeout: 10 * time.Second, Transport: dial}
	do := func(cl *http.Client, method, path string, form url.Values, h map[string]string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, base+path, strings.NewReader(form.Encode()))
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		for k, v := range h {
			if k == "Host" {
				req.Host = v
			} else {
				req.Header.Set(k, v)
			}
		}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.Header.Get("Content-Security-Policy") == "" && resp.StatusCode != 421 {
			t.Error("no CSP on", path)
		}
		return resp.StatusCode, string(raw)
	}
	plain := &http.Client{Transport: dial}
	for _, p := range []string{"/", "/accounts", "/system", "/login?key=wrong", "/login"} {
		if code, _ := do(plain, "GET", p, nil, nil); code != 401 {
			t.Errorf("%s without a session: %d", p, code)
		}
	}
	if code, _ := do(c, "GET", u.RequestURI(), nil, nil); code != 200 {
		t.Fatal("login", code)
	}
	if code, _ := do(plain, "GET", u.RequestURI(), nil, nil); code != 401 {
		t.Error("an access link worked twice:", code)
	}
	if !strings.HasSuffix(u.Hostname(), ".localhost") {
		t.Error("the session cookie would be shared with other local ports:", u.Host)
	}
	if code, _ := do(c, "GET", "/", nil, map[string]string{"Host": "127.0.0.1:" + u.Port()}); code != 401 {
		t.Error("a session works outside its own host name:", code)
	}
	id := url.QueryEscape(e.accs[0].ID)
	var body string
	for _, p := range []string{"/", "/accounts", "/account?id=" + id, "/quota", "/analytics", "/analytics?range=custom&from=2026-01-01&to=2026-01-31&account=" + id, "/analytics?range=1", "/logs", "/system"} {
		code, b := do(c, "GET", p, nil, nil)
		if code != 200 || !strings.Contains(b, "</html>") {
			t.Errorf("%s: %d", p, code)
		}
		if strings.Contains(b, secret) || strings.Contains(b, "dpapi:") || strings.Contains(b, "<script>x") || strings.Contains(b, "ZgotmplZ") {
			t.Errorf("%s leaks or is unsafe", p)
		}
		body = b
	}
	if code, _ := do(c, "GET", "/account?id=missing", nil, nil); code != 404 {
		t.Error("missing account", code)
	}
	if code, _ := do(c, "GET", "/", nil, map[string]string{"Host": "evil.example"}); code != 421 {
		t.Error("DNS rebinding is possible", code)
	}

	if _, b := do(c, "GET", "/", nil, nil); !strings.Contains(b, "only counted by the plugin") {
		t.Error("the standalone program does not explain why there are no tokens")
	}
	now := time.Now().UTC().Truncate(time.Hour)
	if err := e.app.DB.AddUsage(t.Context(), []storage.Usage{
		{Hour: now, AccountID: e.accs[1].ID, Model: "claude-opus-5-6", Requests: 3, Input: 1_000_000, CacheRead: 5_000_000, Output: 50_000},
		{Hour: now.AddDate(0, 0, -20), AccountID: e.accs[2].ID, Model: "claude-sonnet-5-6", Requests: 1, Output: 1_000_000},
		{Hour: now.AddDate(0, 0, -200), AccountID: "claude-gone.json", Model: "claude-next-9", Requests: 1, Input: 777},
	}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct {
		path      string
		want, not []string
	}{
		{"/", []string{"$16.00", "7.05M tokens", "$6.00", "6.05M tokens", "777 tokens are not in the cost"}, []string{"only counted by the plugin"}},
		{"/analytics", []string{"claude-opus-5-6", "b@example.com", "5,000,000", "$6.00"}, []string{"claude-sonnet-5-6", "claude-next-9"}},
		{"/analytics?range=30", []string{"claude-opus-5-6", "claude-sonnet-5-6", "$16.00"}, []string{"claude-next-9"}},
		{"/analytics?range=30&account=" + url.QueryEscape(e.accs[2].ID), []string{"claude-sonnet-5-6", "$10.00"}, []string{"claude-opus-5-6"}},
		{"/analytics?range=custom&from=2020-01-01&to=" + now.AddDate(0, 0, 1).Format("2006-01-02"), []string{"<th>Model</th><th>Cost</th><th>Total tokens</th>", "777 tokens are not in the cost", "not known"}, nil},
		{"/analytics?account=" + id, []string{"No requests in this period"}, nil},
	} {
		code, b := do(c, "GET", p.path, nil, nil)
		for _, s := range p.want {
			if !strings.Contains(b, s) {
				t.Errorf("%s (%d) lacks %q", p.path, code, s)
			}
		}
		for _, s := range p.not {
			if strings.Contains(b, s) {
				t.Errorf("%s shows %q", p.path, s)
			}
		}
	}
	if s, err := r.Status(); err != nil || s.Usage.Tokens != 7_050_777 || s.Usage.Unpriced != 777 {
		t.Errorf("status: %+v %v", s.Usage, err)
	}

	csrf := regexp.MustCompile(`X-CSRF-Token":"([0-9a-f]+)`).FindStringSubmatch(body)
	if csrf == nil {
		t.Fatal("no token in page")
	}
	action := url.Values{"id": {e.accs[1].ID}, "action": {"disable"}}
	if code, _ := do(c, "POST", "/account/action", action, nil); code != 403 {
		t.Error("POST without token", code)
	}
	tok := map[string]string{"X-CSRF-Token": csrf[1]}
	if code, _ := do(c, "POST", "/account/action", action, map[string]string{"X-CSRF-Token": csrf[1], "Origin": "http://evil.example", "Sec-Fetch-Site": "cross-site"}); code != 403 {
		t.Error("cross-origin POST", code)
	}
	if e.state(1) != storage.Active {
		t.Fatal("a rejected request had an effect")
	}
	if code, b := do(c, "POST", "/account/action", action, tok); code != 200 || e.state(1) != storage.ManuallyDisabled {
		t.Error(code, b)
	}
	if code, b := do(c, "POST", "/account/settings", url.Values{"id": {e.accs[3].ID}, "five": {"5"}}, tok); code != 200 {
		t.Error(code, b)
	}
	e.eventually("override applied", func() bool { return e.state(3) == storage.Cooldown5Hour })
	if code, _ := do(c, "POST", "/account/settings", url.Values{"id": {e.accs[3].ID}, "five": {"500"}}, tok); code != 422 {
		t.Error("invalid threshold", code)
	}

	q := url.Values{"five_enabled": {"on"}, "five": {"72"}, "seven": {"88"}, "mode": {"and"}, "release": {"policy"}, "poll_interval": {"5"}, "reset_buffer": {"1"}, "retry_count": {"1"}, "concurrency": {"3"}, "min_gap": {"2"}}
	if code, b := do(c, "POST", "/quota", q, tok); code != 200 {
		t.Error(code, b)
	}
	if g := e.cfg.Get().Quota; g.FiveHour.Threshold != 72 || g.SevenDay.Enabled || g.EnforcementMode != "and" || g.PollIntervalMinutes != 5 {
		t.Errorf("%+v", g)
	}

	// Balancing: account 1 is disabled, 3 cools down, 2 has used least.
	priorities := func() (out [4]int) {
		e.srv.Edit(func() {
			for i, a := range e.accs {
				out[i] = a.Priority
			}
		})
		return out
	}
	if _, b := do(c, "GET", "/", nil, nil); strings.Contains(b, "Used first") || priorities() != [4]int{} {
		t.Error("balancing must be off until it is switched on")
	}
	e.edit(2, func(a *mock.Account) { a.Seven = 5 })
	q.Set("min_gap", "51")
	if code, _ := do(c, "POST", "/quota", q, tok); code != 422 {
		t.Error("invalid gap", code)
	}
	q.Set("balance_enabled", "on")
	q.Set("min_gap", "3")
	if code, b := do(c, "POST", "/quota", q, tok); code != 200 || e.cfg.Get().Balance != (config.Balance{Enabled: true, MinGap: 3}) {
		t.Error(code, b, e.cfg.Get().Balance)
	}
	e.eventually("ordered by usage", func() bool { return priorities() == [4]int{3, 2, 4, 1} })
	e.eventually("main account in the status", func() bool {
		s, err := r.Status()
		return err == nil && s.Balance == app.BalanceStatus{Enabled: true, MinGap: 3, MainID: e.accs[2].ID, Main: e.accs[2].Email, Applied: true}
	})
	if _, b := do(c, "GET", "/accounts", nil, nil); strings.Count(b, "Used first") != 1 {
		t.Error("the account in use is not marked")
	}
	if _, b := do(c, "GET", "/quota", nil, nil); !regexp.MustCompile(`name="balance_enabled" checked`).MatchString(b) || !strings.Contains(b, `value="3"`) {
		t.Error("the form does not show the saved settings")
	}
	q.Del("balance_enabled")
	if code, b := do(c, "POST", "/quota", q, tok); code != 200 {
		t.Error(code, b)
	}
	e.eventually("original priorities", func() bool {
		s, err := r.Status()
		return err == nil && priorities() == [4]int{} && s.Balance == app.BalanceStatus{MinGap: 3}
	})

	// The stored key must not be sent to a new address without re-entry.
	cur := e.cfg.Get()
	sys := url.Values{"base_url": {"http://127.0.0.1:1"}, "request_timeout": {"30"}, "process_mode": {"managed"}, "executable_path": {`C:\Windows\System32\cmd.exe`}, "arguments": {"/c"}, "startup_timeout": {"60"}, "max_restarts": {"5"}, "dashboard_port": {u.Port()}, "log_level": {"debug"}, "retention_days": {"30"}}
	if code, _ := do(c, "POST", "/system", sys, tok); code != 422 || e.cfg.Get().CLIProxy.BaseURL != cur.CLIProxy.BaseURL {
		t.Error("address change without key", code)
	}
	sys.Set("base_url", cur.CLIProxy.BaseURL)
	if code, b := do(c, "POST", "/system", sys, tok); code != 200 || e.cfg.Get().Logging.Level != "debug" {
		t.Error(code, b)
	}
	if p := e.cfg.Get().Process; p.Mode != cur.Process.Mode || p.ExecutablePath != "" || len(p.Arguments) != 0 {
		t.Errorf("the dashboard changed what gets executed: %+v", p)
	}
	t.Setenv(config.EnvManagementKey, secret)
	sys.Set("base_url", "http://127.0.0.1:1")
	sys.Set("management_key", "other")
	if code, _ := do(c, "POST", "/system", sys, tok); code != 422 || e.cfg.Get().CLIProxy.BaseURL != cur.CLIProxy.BaseURL {
		t.Error("the environment key can be redirected", code)
	}
	os.Unsetenv(config.EnvManagementKey)
	if k, _ := e.cfg.ManagementKey(); k != secret {
		t.Error("an empty key field must keep the stored key")
	}

	// Stopping the dashboard leaves monitoring alone.
	if err := r.StopDashboard(); err != nil {
		t.Fatal(err)
	}
	if _, err := plain.Get(base); err == nil {
		t.Error("dashboard still answers")
	}
	// A *.localhost name may resolve to either address, so both must be ours.
	if squatter, err := net.Listen("tcp6", "[::1]:"+u.Port()); err != nil {
		t.Log("no IPv6 loopback here:", err)
	} else {
		if link, err := r.StartDashboard(); err == nil {
			t.Error("handed out a sign-in link while someone else holds [::1]:", link)
		}
		if conn, err := net.Dial("tcp4", "127.0.0.1:"+u.Port()); err == nil {
			conn.Close()
			t.Error("a failed start keeps the IPv4 port")
		}
		squatter.Close()
	}
	if link, err = r.StartDashboard(); err != nil {
		t.Fatal(err)
	}
	if ln, err := net.Listen("tcp6", "[::1]:"+u.Port()); err == nil {
		ln.Close()
		t.Error("[::1] is left free for another program")
	}
	again, _ := url.Parse(link)
	if code, _ := do(c, "GET", "/", nil, map[string]string{"Host": again.Host}); code != 401 {
		t.Error("a session survived a dashboard restart", code)
	}
	before, _ := r.Status()
	_ = r.Poll()
	e.eventually("monitoring continues", func() bool {
		s, _ := r.Status()
		return s.Sync.LastSyncAt.After(before.Sync.LastSyncAt)
	})
}
