// Package web is the optional dashboard: a thin HTML layer over app.App.
package web

import (
	"bytes"
	"cmp"
	"crypto/subtle"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"cpa-quota-manager/internal/app"
	"cpa-quota-manager/internal/config"
	"cpa-quota-manager/internal/logging"
	"cpa-quota-manager/internal/quota"
	"cpa-quota-manager/internal/security"
	"cpa-quota-manager/internal/storage"
	"cpa-quota-manager/internal/usage"
	webui "cpa-quota-manager/web"
)

const cookieName = "cpaqm_session"

// sessionTTL ends a browser session; stopping the dashboard ends all of them.
const sessionTTL = 12 * time.Hour

type session struct {
	csrf    string
	expires time.Time
}

type server struct {
	app   *app.App
	pages map[string]*template.Template

	mu       sync.Mutex
	sessions map[string]session
}

func (s *server) signIn() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for id, v := range s.sessions {
		if now.After(v.expires) {
			delete(s.sessions, id)
		}
	}
	id := security.NewToken()
	s.sessions[id] = session{security.NewToken(), now.Add(sessionTTL)}
	return id
}

// csrf returns the token of the request's session, or "" without a session.
func (s *server) csrf(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.sessions[c.Value]; ok && time.Now().Before(v.expires) {
		return v.csrf
	}
	return ""
}

// Handler builds the dashboard. Every route except /login and the static
// assets requires a session, which only a one-time access link can open, and is served
// under name only.
func Handler(a *app.App, name string) (http.Handler, error) {
	s := &server{app: a, sessions: map[string]session{}, pages: map[string]*template.Template{}}
	base, err := template.New("").Funcs(funcs).ParseFS(webui.FS, "templates/layout.html", "templates/partials.html")
	if err != nil {
		return nil, err
	}
	for _, p := range []string{"overview", "accounts", "account", "quota", "analytics", "logs", "system"} {
		t, err := base.Clone()
		if err != nil {
			return nil, err
		}
		if s.pages[p], err = t.ParseFS(webui.FS, "templates/"+p+".html"); err != nil {
			return nil, err
		}
	}

	private := http.NewServeMux()
	private.HandleFunc("GET /{$}", s.overview)
	private.HandleFunc("GET /accounts", s.accounts)
	private.HandleFunc("GET /account", s.account)
	private.HandleFunc("GET /quota", s.quota)
	private.HandleFunc("GET /analytics", s.analytics)
	private.HandleFunc("GET /logs", s.logs)
	private.HandleFunc("GET /system", s.system)
	private.HandleFunc("POST /account/action", s.postAction)
	private.HandleFunc("POST /account/settings", s.postAccountSettings)
	private.HandleFunc("POST /quota", s.postQuota)
	private.HandleFunc("POST /system", s.postSystem)
	private.HandleFunc("POST /autostart", s.postAutostart)
	private.HandleFunc("POST /poll", func(w http.ResponseWriter, r *http.Request) {
		a.Poll()
		s.flash(w, nil, "Checking all accounts now.")
	})

	static, err := fs.Sub(webui.FS, "static")
	if err != nil {
		return nil, err
	}
	files := http.StripPrefix("/static/", http.FileServerFS(static))
	root := http.NewServeMux()
	root.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=3600")
		files.ServeHTTP(w, r)
	})
	root.Handle("GET /favicon.ico", http.RedirectHandler("/static/icon.svg", http.StatusFound))
	root.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		if hostname(r) != name || !a.RedeemDashboardKey(r.URL.Query().Get("key")) {
			s.denied(w)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.signIn(), Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int(sessionTTL.Seconds())})
		w.Header().Set("Cache-Control", "no-store")
		// A same-origin hop, because Strict cookies are withheld when the link
		// was opened from another site.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=/"><title>Opening dashboard</title><a href="/">Open the dashboard</a>`)
	})
	root.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		csrf := s.csrf(r)
		if hostname(r) != name || csrf == "" {
			s.denied(w)
			return
		}
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(csrf)) != 1 {
				http.Error(w, "missing or invalid CSRF token; reload the page", http.StatusForbidden)
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		private.ServeHTTP(w, r)
	})

	return hardened(name, http.NewCrossOriginProtection().Handler(root)), nil
}

// hardened rejects foreign Host headers (DNS rebinding) and sets strict headers.
func hardened(name string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Plain loopback addresses only ever get the "access link needed" page.
		if host := hostname(r); host != name && !config.IsLoopbackHost(host) {
			http.Error(w, "unexpected host", http.StatusMisdirectedRequest)
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func hostname(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.Trim(host, "[]"))
}

func (s *server) denied(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	fmt.Fprint(w, `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>Access link needed</title><link rel="stylesheet" href="/static/app.css"><main class="gate"><h1>Open this dashboard with its access link</h1><p>Run this command in a terminal and open the link it prints:</p><pre>cpa-quota-manager dashboard</pre></main></html>`)
}

type page struct {
	Title, Nav string
	CSRF       string
	Status     app.Status
	Data       any
}

func (s *server) render(w http.ResponseWriter, r *http.Request, name, title string, data any) {
	st, err := s.app.Status(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	entry := "layout"
	if r.Header.Get("HX-Request") == "true" {
		entry = "live" // polling refreshes only the live region
	}
	nav := name
	if name == "account" {
		nav = "accounts"
	}
	var buf bytes.Buffer
	if err := s.pages[name].ExecuteTemplate(&buf, entry, page{title, nav, s.csrf(r), st, data}); err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

func (s *server) fail(w http.ResponseWriter, err error) {
	if errors.Is(err, storage.ErrNotFound) {
		http.Error(w, "account not found", http.StatusNotFound)
		return
	}
	s.app.Log.Error("dashboard request failed", "error", err)
	http.Error(w, "internal error; see the application log", http.StatusInternalServerError)
}

// flash answers a mutation with a message and asks the page to refresh.
func (s *server) flash(w http.ResponseWriter, err error, ok string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	class, msg := "ok", ok
	if err != nil {
		class, msg = "bad", err.Error()
		w.WriteHeader(http.StatusUnprocessableEntity)
	} else {
		w.Header().Set("HX-Trigger", "refresh")
	}
	fmt.Fprintf(w, `<p class="%s">%s</p>`, class, template.HTMLEscapeString(msg))
}

type row struct {
	storage.Account
	Eff         quota.Settings
	Five, Seven gauge
	First       bool // in use while balancing is on
}

// gauge is one usage bar with its threshold notch.
type gauge struct {
	Known     bool
	Used      float64
	Bar       float64
	Remaining float64
	Limit     float64 // 0 when this window is not enforced
	Reset     time.Time
	Level     string
}

func newGauge(v *float64, reset time.Time, on bool, limit float64) gauge {
	g := gauge{Reset: reset}
	if on {
		g.Limit = limit
	}
	if v == nil {
		return g
	}
	g.Known, g.Used, g.Bar, g.Remaining, g.Level = true, *v, min(*v, 100), max(0, 100-*v), "normal"
	if on && *v >= limit {
		g.Level = "over"
	} else if on && *v >= limit-quota.ApproachMargin {
		g.Level = "near"
	}
	return g
}

func (s *server) row(a storage.Account) row {
	e := quota.Effective(s.app.Cfg.Get().Quota, a.Overrides)
	return row{Account: a, Eff: e,
		Five:  newGauge(a.FiveUtil, a.FiveReset, e.Monitor && e.Five.Enabled, e.Five.Threshold),
		Seven: newGauge(a.SevenUtil, a.SevenReset, e.Monitor && e.Seven.Enabled, e.Seven.Threshold)}
}

func (s *server) rows(r *http.Request) ([]row, error) {
	list, err := s.app.DB.Accounts(r.Context())
	if err != nil {
		return nil, err
	}
	main := ""
	if s.app.Cfg.Get().Balance.Enabled {
		if main, _, err = s.app.Engine.BalanceState(r.Context()); err != nil {
			return nil, err
		}
	}
	out := make([]row, 0, len(list))
	for _, a := range list {
		x := s.row(a)
		x.First = a.Present && a.ID == main
		out = append(out, x)
	}
	return out, nil
}

type spent struct {
	Period string
	usage.Total
}

// spent sums the tokens of the latest periods. The status has the all-time total.
func (s *server) spent(r *http.Request) ([]spent, error) {
	now := time.Now()
	out := []spent{}
	for _, p := range []struct {
		name string
		from time.Time
	}{
		{"Today", time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)},
		{"Last 7 days", now.AddDate(0, 0, -7)}, {"Last 30 days", now.AddDate(0, 0, -30)},
	} {
		rows, err := s.app.DB.Usage(r.Context(), storage.Filter{From: p.from})
		if err != nil {
			return nil, err
		}
		out = append(out, spent{p.name, usage.Sum(rows)})
	}
	return out, nil
}

func (s *server) overview(w http.ResponseWriter, r *http.Request) {
	rows, err := s.rows(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var near []row
	for _, x := range rows {
		if x.Present && !x.RemoteDisabled && (x.Five.Level == "near" || x.Seven.Level == "near") {
			near = append(near, x)
		}
	}
	events, err := s.app.DB.Events(r.Context(), storage.Filter{Limit: 8})
	if err != nil {
		s.fail(w, err)
		return
	}
	spent, err := s.spent(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, r, "overview", "Overview", map[string]any{"Rows": rows, "Near": near, "Events": events, "Spent": spent})
}

func (s *server) accounts(w http.ResponseWriter, r *http.Request) {
	rows, err := s.rows(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, r, "accounts", "Accounts", map[string]any{"Rows": rows})
}

func (s *server) account(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := s.app.DB.Account(ctx, r.URL.Query().Get("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	x := s.row(a)
	to := time.Now()
	from := to.AddDate(0, 0, -7)
	snaps, err := s.app.DB.SnapshotPeaks(ctx, storage.Filter{AccountID: a.ID, From: from, To: to}, to.Sub(from)/buckets)
	if err != nil {
		s.fail(w, err)
		return
	}
	cool, err1 := s.app.DB.Cooldowns(ctx, storage.Filter{AccountID: a.ID, Limit: 20})
	trans, err2 := s.app.DB.Transitions(ctx, storage.Filter{AccountID: a.ID, Limit: 20})
	all, err3 := s.app.DB.Events(ctx, storage.Filter{AccountID: a.ID, Limit: 200})
	if err := errors.Join(err1, err2, err3); err != nil {
		s.fail(w, err)
		return
	}
	var problems []storage.Event
	for _, e := range all {
		if (e.Level == "warn" || e.Level == "error") && e.Kind != "threshold.reached" && len(problems) < 20 {
			problems = append(problems, e)
		}
	}
	one := []seriesInput{{ID: a.ID, Name: a.DisplayName(), Slot: 1}}
	s.render(w, r, "account", a.DisplayName(), map[string]any{
		"Row": x, "Global": s.app.Cfg.Get().Quota, "Cooldowns": cool, "Transitions": trans, "Problems": problems,
		"Charts": []chart{
			buildChart(wide, "5-hour usage, last 7 days", one, snaps, five, from, to, x.Five.Limit),
			buildChart(wide, "7-day usage, last 7 days", one, snaps, seven, from, to, x.Seven.Limit),
		},
	})
}

func (s *server) quota(w http.ResponseWriter, r *http.Request) {
	c := s.app.Cfg.Get()
	s.render(w, r, "quota", "Quota settings", struct {
		config.Quota
		Balance config.Balance
	}{c.Quota, c.Balance})
}

// usageTable lists tokens and costs per model or account.
type usageTable struct {
	Label string
	Rows  []usage.Group
	Sum   *usage.Total // nil without a last line for the total
}

func (s *server) analytics(w http.ResponseWriter, r *http.Request) {
	ctx, q := r.Context(), r.URL.Query()
	accounts, err := s.app.DB.Accounts(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	now := time.Now()
	from, to := now.AddDate(0, 0, -7), now
	span := q.Get("range")
	switch span {
	case "1":
		from = now.AddDate(0, 0, -1)
	case "30":
		from = now.AddDate(0, 0, -30)
	case "90":
		from = now.AddDate(0, 0, -90)
	case "custom":
		f, err1 := time.ParseInLocation("2006-01-02", q.Get("from"), time.Local)
		t, err2 := time.ParseInLocation("2006-01-02", q.Get("to"), time.Local)
		if err1 == nil && err2 == nil && !t.Before(f) {
			from, to = f, t.AddDate(0, 0, 1)
		} else {
			span = "7"
		}
	default:
		span = "7"
	}
	id := q.Get("account")
	// A colour belongs to an account, so filtering never repaints it.
	var in []seriesInput
	var shown []storage.Account
	skipped := 0
	for i, a := range accounts {
		if id != "" && a.ID != id {
			continue
		}
		if len(in) == maxSeries {
			skipped++
			continue
		}
		shown = append(shown, a)
		in = append(in, seriesInput{a.ID, a.DisplayName(), i%maxSeries + 1})
	}
	f := storage.Filter{AccountID: id, From: from, To: to, Limit: 100}
	peaks, err := s.app.DB.SnapshotPeaks(ctx, f, to.Sub(from)/buckets)
	if err != nil {
		s.fail(w, err)
		return
	}
	snaps, err3 := s.app.DB.Snapshots(ctx, f)
	total, err4 := s.app.DB.CountSnapshots(ctx, f)
	cool, err1 := s.app.DB.Cooldowns(ctx, f)
	trans, err2 := s.app.DB.Transitions(ctx, f)
	tokens, err5 := s.app.DB.Usage(ctx, f)
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		s.fail(w, err)
		return
	}
	g := s.app.Cfg.Get().Quota
	sevenLimit := 0.0
	if g.SevenDay.Enabled {
		sevenLimit = g.SevenDay.Threshold
	}
	// The 5-hour window rises and falls several times a day, so accounts drawn
	// on top of each other are unreadable. Each one gets its own small chart.
	var fives []chart
	for i, a := range shown {
		x, sz := s.row(a), small
		if len(shown) == 1 {
			sz, sevenLimit = wide, x.Seven.Limit
		}
		fives = append(fives, buildChart(sz, in[i].Name, in[i:i+1], peaks, five, from, to, x.Five.Limit))
	}
	names := map[string]string{}
	for _, a := range accounts {
		names[a.ID] = a.DisplayName()
	}
	sum := usage.Sum(tokens)
	models := usageTable{"Model", usage.By(tokens, func(u storage.Usage) string { return u.Model }), &sum}
	users := usageTable{"Account", usage.By(tokens, func(u storage.Usage) string { return cmp.Or(names[u.AccountID], u.AccountID, "unknown") }), nil}
	s.render(w, r, "analytics", "Usage analytics", map[string]any{
		"Tokens": sum, "Models": models, "Users": users,
		"Accounts": accounts, "Account": id, "Range": span, "From": from.Local().Format("2006-01-02"), "To": to.Add(-time.Second).Local().Format("2006-01-02"),
		"Skipped": skipped, "Cooldowns": cool, "Transitions": trans, "Snapshots": snaps, "Total": total,
		"Five": fives, "Seven": buildChart(wide, "7-day usage", in, peaks, seven, from, to, sevenLimit),
	})
}

func (s *server) logs(w http.ResponseWriter, r *http.Request) {
	events, err := s.app.DB.Events(r.Context(), storage.Filter{Limit: 200})
	if err != nil {
		s.fail(w, err)
		return
	}
	lines, _ := logging.Tail(app.LogPath(s.app.Cfg), 200)
	s.render(w, r, "logs", "Activity logs", map[string]any{"Events": events, "Log": strings.Join(lines, "\n")})
}

func (s *server) system(w http.ResponseWriter, r *http.Request) {
	c := s.app.Cfg.Get()
	key, keyErr := s.app.Cfg.ManagementKey()
	s.render(w, r, "system", "System settings", map[string]any{
		"Config": c.Redacted(), "HasKey": key != "", "KeyError": keyErr != nil,
		"Arguments": strings.Join(c.Process.Arguments, " "), "Autostart": app.DefaultAutostart.Status(), "Path": s.app.Cfg.Path(),
	})
}

func (s *server) postAction(w http.ResponseWriter, r *http.Request) {
	id, action := r.PostFormValue("id"), r.PostFormValue("action")
	err := s.app.AccountAction(r.Context(), id, action)
	s.flash(w, err, map[string]string{
		"enable": "Account enabled.", "disable": "Account disabled. It stays off until you enable it.",
		"adopt": "Quota Manager now manages this account and will reactivate it after a verified reset.",
	}[action])
}

func optional[T any](v string, parse func(string) (T, error)) (*T, error) {
	if v = strings.TrimSpace(v); v == "" {
		return nil, nil
	}
	x, err := parse(v)
	return &x, err
}

func percent(v string) (float64, error) {
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a percentage", v)
	}
	return f, nil
}

func text(v string) (string, error) { return v, nil }

func (s *server) postAccountSettings(w http.ResponseWriter, r *http.Request) {
	var o storage.Overrides
	if r.PostFormValue("reset") == "" {
		var e [5]error
		o.Monitor, e[0] = optional(r.PostFormValue("monitor"), strconv.ParseBool)
		o.FiveThreshold, e[1] = optional(r.PostFormValue("five"), percent)
		o.SevenThreshold, e[2] = optional(r.PostFormValue("seven"), percent)
		o.Mode, e[3] = optional(r.PostFormValue("mode"), text)
		o.Release, e[4] = optional(r.PostFormValue("release"), text)
		if err := errors.Join(e[:]...); err != nil {
			s.flash(w, err, "")
			return
		}
	}
	s.flash(w, s.app.SetOverrides(r.Context(), r.PostFormValue("id"), o), "Account settings saved.")
}

// form reads typed fields and collects every error.
type form struct {
	r    *http.Request
	errs []error
}

func (f *form) on(name string) bool { return f.r.PostFormValue(name) == "on" }

func (f *form) int(name string) int {
	n, err := strconv.Atoi(strings.TrimSpace(f.r.PostFormValue(name)))
	if err != nil {
		f.errs = append(f.errs, fmt.Errorf("%s must be a whole number", strings.ReplaceAll(name, "_", " ")))
	}
	return n
}

func (f *form) percent(name string) float64 {
	v, err := percent(strings.TrimSpace(f.r.PostFormValue(name)))
	if err != nil {
		f.errs = append(f.errs, err)
	}
	return v
}

func (f *form) str(name string) string { return strings.TrimSpace(f.r.PostFormValue(name)) }

func (s *server) postQuota(w http.ResponseWriter, r *http.Request) {
	f := &form{r: r}
	err := s.app.Cfg.Update(func(c *config.Config) error {
		c.Quota = config.Quota{
			FiveHour:        config.Window{Enabled: f.on("five_enabled"), Threshold: f.percent("five")},
			SevenDay:        config.Window{Enabled: f.on("seven_enabled"), Threshold: f.percent("seven")},
			EnforcementMode: f.str("mode"), CooldownRelease: f.str("release"), MonitorOnly: f.on("monitor_only"),
			PollIntervalMinutes: f.int("poll_interval"), ResetBufferMinutes: f.int("reset_buffer"),
			RetryCount: f.int("retry_count"), MaxConcurrentRequests: f.int("concurrency"),
		}
		c.Balance = config.Balance{Enabled: f.on("balance_enabled"), MinGap: f.int("min_gap")}
		return errors.Join(f.errs...)
	})
	s.flash(w, err, "Quota settings saved and in use.")
}

func (s *server) postSystem(w http.ResponseWriter, r *http.Request) {
	f := &form{r: r}
	key := f.str("management_key")
	err := s.app.Cfg.Update(func(c *config.Config) error {
		// The key must not follow a changed address to another server.
		if next := f.str("base_url"); origin(next) != origin(c.CLIProxy.BaseURL) {
			if os.Getenv(config.EnvManagementKey) != "" {
				return errors.New("the address cannot be changed here while " + config.EnvManagementKey + " supplies the key; use `config set cliproxy.base_url`")
			}
			if key == "" && c.CLIProxy.ManagementKey != "" {
				return errors.New("enter the management key again when you change the CLIProxyAPI address")
			}
			c.CLIProxy.ManagementKey = ""
		}
		c.CLIProxy.BaseURL, c.CLIProxy.RequestTimeoutSeconds = f.str("base_url"), f.int("request_timeout")
		// What gets executed is deliberately not editable from a browser.
		if p := &c.Process; !s.app.Embedded() {
			p.AutoStart, p.AutoRestart, p.StopManagedProcessOnExit = f.on("auto_start"), f.on("auto_restart"), f.on("stop_on_exit")
			p.StartupTimeoutSeconds, p.MaxRestartAttempts = f.int("startup_timeout"), f.int("max_restarts")
		}
		c.Dashboard.Enabled, c.Dashboard.Port = f.on("dashboard_enabled"), f.int("dashboard_port")
		c.Logging.Level, c.Storage.RetentionDays = f.str("log_level"), f.int("retention_days")
		return errors.Join(f.errs...)
	})
	if err == nil && key != "" {
		err = s.app.Cfg.SetManagementKey(key)
	}
	msg := "System settings saved. Process settings apply to the next start of CLIProxyAPI."
	if s.app.Embedded() {
		msg = "System settings saved."
	}
	s.flash(w, err, msg)
}

func origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

func (s *server) postAutostart(w http.ResponseWriter, r *http.Request) {
	if s.app.Embedded() {
		s.flash(w, errors.New("the plugin starts together with CLIProxyAPI"), "")
		return
	}
	if r.PostFormValue("enable") == "true" {
		how, err := app.DefaultAutostart.Enable(s.app.Cfg.Path())
		s.flash(w, err, "Autostart enabled through "+how+".")
		return
	}
	s.flash(w, app.DefaultAutostart.Disable(), "Autostart disabled.")
}

var funcs = template.FuncMap{
	"usd": usage.USD, "short": usage.Short, "exact": usage.Exact,
	"day": func(t time.Time) string { return t.Local().Format("2 Jan 2006") },
	"pct": func(v float64) string { return fmt.Sprintf("%.0f%%", v) },
	"pctp": func(v *float64) string {
		if v == nil {
			return "-"
		}
		return fmt.Sprintf("%.1f%%", *v)
	},
	"num": func(v *float64) string {
		if v == nil {
			return ""
		}
		return strconv.FormatFloat(*v, 'f', -1, 64)
	},
	"str": func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	},
	"tri": func(v *bool) string {
		if v == nil {
			return ""
		}
		return strconv.FormatBool(*v)
	},
	"when": func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.Local().Format("02 Jan 15:04")
	},
	"rel": func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		d := time.Until(t)
		suffix, prefix := "", "in "
		if d < 0 {
			d, prefix, suffix = -d, "", " ago"
		}
		switch {
		case d < time.Minute:
			return prefix + fmt.Sprintf("%ds", int(d.Seconds())) + suffix
		case d < time.Hour:
			return prefix + fmt.Sprintf("%dm", int(d.Minutes())) + suffix
		case d < 48*time.Hour:
			return prefix + fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60) + suffix
		default:
			return prefix + fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24) + suffix
		}
	},
	"state": func(s storage.State) map[string]string {
		m := map[storage.State][3]string{
			storage.Active: {"good", "●", "Active"}, storage.Cooldown5Hour: {"hold", "◔", "Cooldown, 5-hour"},
			storage.Cooldown7Day: {"hold", "◑", "Cooldown, 7-day"}, storage.CooldownBoth: {"hold", "◕", "Cooldown, both"},
			storage.ManuallyDisabled: {"off", "■", "Disabled by you"}, storage.ExternallyDisabled: {"off", "□", "Disabled elsewhere"},
			storage.Error: {"bad", "✕", "Error"}, storage.Unknown: {"unk", "?", "Unknown"},
		}[s]
		return map[string]string{"Class": m[0], "Icon": m[1], "Label": m[2]}
	},
	"arrow": func(s string) string { return strings.ReplaceAll(s, " -> ", " → ") },
	"add":   func(a, b float64) float64 { return a + b },
	"sub":   func(a, b float64) float64 { return a - b },
}
