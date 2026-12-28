// Package app wires the core engine together. The CLI and the web dashboard are
// both thin layers over the App type.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"cpa-quota-manager/internal/backend"
	"cpa-quota-manager/internal/cliproxy"
	"cpa-quota-manager/internal/config"
	"cpa-quota-manager/internal/logging"
	"cpa-quota-manager/internal/process"
	"cpa-quota-manager/internal/quota"
	"cpa-quota-manager/internal/rotation"
	"cpa-quota-manager/internal/scheduler"
	"cpa-quota-manager/internal/security"
	"cpa-quota-manager/internal/storage"
	"cpa-quota-manager/internal/usage"
)

// Version is replaced at build time with -ldflags -X.
var Version = "dev"

const (
	metaProcess = "managed_process"
)

type App struct {
	Cfg    *config.Manager
	DB     *storage.DB
	Client *cliproxy.Client
	Engine *rotation.Engine
	Sched  *scheduler.Scheduler
	Proc   *process.Manager // nil in the plugin
	Log    *slog.Logger

	// Usage receives the tokens of each request; nil outside the plugin, which
	// is the only one CLIProxyAPI reports them to.
	Usage *usage.Buffer

	// DashboardHandler builds the optional web UI; nil when not linked in.
	// It must serve signed-in pages under the given host name only.
	DashboardHandler func(a *App, name string) (http.Handler, error)

	backend  *backend.Backend
	embedded bool // runs inside CLIProxyAPI as a plugin

	level   slog.LevelVar
	logFile *logging.RotatingFile
	cpaLog  *logging.RotatingFile
	started time.Time
	running bool
	stop    context.CancelFunc

	dashMu   sync.Mutex
	dashSrv  *http.Server
	dashAddr string
	dashName string               // random *.localhost name of this start
	dashKeys map[string]time.Time // unused sign-in keys and their expiry

	lastPrune time.Time
}

// LogPath is the application log next to the database.
func LogPath(cfg *config.Manager) string { return filepath.Join(cfg.DataDir(), "logs", "app.log") }

// CrashPath receives the stack trace if the program ever panics. A background
// process has no console, so the trace would otherwise be lost.
func CrashPath(cfg *config.Manager) string { return filepath.Join(cfg.DataDir(), "logs", "crash.log") }

func captureCrashes(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close() // SetCrashOutput keeps its own handle
	return debug.SetCrashOutput(f, debug.CrashOptions{})
}

// ProxyLogPath holds captured output of a managed CLIProxyAPI.
func ProxyLogPath(cfg *config.Manager) string {
	return filepath.Join(cfg.DataDir(), "logs", "cliproxy.log")
}

// Open prepares the core without starting any background work.
func Open(cfg *config.Manager, console io.Writer) (*App, error) {
	logFile, err := logging.OpenRotating(LogPath(cfg))
	if err != nil {
		return nil, fmt.Errorf("open log: %w", err)
	}
	a := &App{Cfg: cfg, logFile: logFile, started: time.Now()}
	a.level.Set(logging.ParseLevel(cfg.Get().Logging.Level))
	var out io.Writer = logFile
	if console != nil {
		out = io.MultiWriter(logFile, console)
	}
	a.Log = logging.New(out, &a.level, func() []string {
		k, _ := cfg.ManagementKey()
		return []string{k}
	})
	if a.DB, err = storage.Open(cfg.DatabasePath()); err != nil {
		logFile.Close()
		return nil, err
	}
	a.Client = cliproxy.New(func() cliproxy.Settings {
		c := cfg.Get().CLIProxy
		key, keyErr := cfg.ManagementKey()
		return cliproxy.Settings{BaseURL: c.BaseURL, Key: key, KeyErr: keyErr, Timeout: time.Duration(c.RequestTimeoutSeconds) * time.Second}
	})
	a.backend, err = backend.New(context.Background(), a.Client, a.DB, func() bool {
		return a.Engine.Observe || cfg.Get().Quota.MonitorOnly
	})
	if err != nil {
		a.DB.Close()
		logFile.Close()
		return nil, err
	}
	a.Engine = rotation.New(func() config.Quota { return cfg.Get().Quota }, a.backend, a.DB, a.Log)
	a.Engine.Balance = func() config.Balance { return cfg.Get().Balance }
	a.Sched = scheduler.New(a.Engine.Cycle, func() time.Duration {
		return time.Duration(cfg.Get().Quota.PollIntervalMinutes) * time.Minute
	}, a.Log)
	return a, nil
}

// Embed prepares the app to run inside CLIProxyAPI. Accounts are not disabled;
// skip receives the accounts CLIProxyAPI must not pick, now and on each change.
func (a *App) Embed(skip func(ids []string)) {
	a.embedded = true
	a.backend.Embed(skip)
}

// Embedded reports whether the app runs inside CLIProxyAPI.
func (a *App) Embedded() bool { return a.embedded }

// safely keeps a bug in this program from taking CLIProxyAPI down with it. The
// standalone program may crash, which leaves a trace in crash.log.
func (a *App) safely(f func()) {
	if a.embedded {
		defer func() {
			if p := recover(); p != nil {
				a.Log.Error("internal error", "error", p, "stack", string(debug.Stack()))
			}
		}()
	}
	f()
}

// Close releases files. Call it after Run has returned.
func (a *App) Close() {
	a.DB.Close()
	if a.cpaLog != nil {
		a.cpaLog.Close()
	}
	a.logFile.Close()
}

// Options select behaviour for one run without changing the configuration.
type Options struct {
	MonitorOnly bool
	Dashboard   bool
}

// Run operates the engine until ctx is cancelled or Stop is called.
func (a *App) Run(ctx context.Context, opt Options) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.stop, a.running, a.started = cancel, true, time.Now()
	a.Engine.Observe = opt.MonitorOnly

	if err := captureCrashes(CrashPath(a.Cfg)); err != nil {
		a.Log.Warn("crash traces will not be saved", "error", err)
	}
	defer debug.SetCrashOutput(nil, debug.CrashOptions{})
	ctl, err := a.startControl()
	if err != nil {
		return fmt.Errorf("start control channel: %w", err)
	}
	defer ctl.close()

	if ctl.unclean {
		a.Engine.Event(ctx, slog.LevelWarn, "app.interrupted", "", "the previous run ended without a normal stop: it was killed or crashed (see crash.log), or Windows shut down")
	}
	prev := a.Cfg.Get()
	a.Engine.Event(ctx, slog.LevelInfo, "app.started", "", fmt.Sprintf("Quota Manager %s started (process %d, monitor only: %v, plugin: %v)", Version, os.Getpid(), opt.MonitorOnly || prev.Quota.MonitorOnly, a.embedded))

	var cfgMu sync.Mutex
	a.Cfg.OnChange(func() {
		cfgMu.Lock()
		defer cfgMu.Unlock()
		next := a.Cfg.Get()
		a.level.Set(logging.ParseLevel(next.Logging.Level))
		a.Engine.Event(ctx, slog.LevelInfo, "config.updated", "", "configuration updated")
		if prev.Dashboard != next.Dashboard {
			// Asynchronous: the request that saved the setting may itself be
			// served by the dashboard that is about to restart.
			from := prev.Dashboard
			go a.safely(func() { a.applyDashboard(from, next.Dashboard) })
		}
		prev = next
		a.Sched.Changed()
	})
	defer a.Cfg.OnChange(nil)

	a.Sched.Reload = func() {
		if _, err := a.Cfg.ReloadIfChanged(); err != nil {
			a.Log.Error("configuration change ignored, keeping the previous settings", "error", err)
		}
		a.prune(ctx)
	}
	a.Sched.Connection = func(ctx context.Context, ok bool, err error) {
		if ok {
			api, ver := a.Client.Info()
			a.Engine.Event(ctx, slog.LevelInfo, "cliproxy.connected", "", fmt.Sprintf("connected to CLIProxyAPI %s (Management API %s)", ver, api))
			return
		}
		a.Engine.Event(ctx, slog.LevelWarn, "cliproxy.disconnected", "", fmt.Sprintf("CLIProxyAPI is not available: %v", err))
	}
	if !a.embedded {
		if err := a.setupProcess(ctx); err != nil {
			return err
		}
	}

	if opt.Dashboard || prev.Dashboard.Enabled {
		if _, err := a.StartDashboard(); err != nil {
			a.Log.Error("dashboard not started; monitoring continues", "error", err)
		}
	}

	var wg sync.WaitGroup
	if a.Proc != nil {
		wg.Go(func() { a.Proc.Run(ctx) })
	}
	wg.Go(func() { a.keep(ctx, func() { a.Sched.Run(ctx) }) })
	if a.Usage != nil {
		wg.Go(func() { a.keep(ctx, func() { a.storeUsage(ctx) }) })
	}
	wg.Wait()

	a.StopDashboard()
	if a.Proc != nil {
		a.Proc.Shutdown()
	}
	if a.Usage != nil {
		a.flushUsage()
	}
	a.Engine.Event(context.WithoutCancel(ctx), slog.LevelInfo, "app.stopped", "", "Quota Manager stopped; account states are preserved")
	return nil
}

// keep runs f again whenever it ends before ctx does.
func (a *App) keep(ctx context.Context, f func()) {
	for ctx.Err() == nil {
		a.safely(f)
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}

// storeUsage writes token counters as they come in, until ctx or writing ends.
func (a *App) storeUsage(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.Usage.Ready():
			if !a.flushUsage() {
				return // what is left stays in the buffer
			}
		}
	}
}

func (a *App) flushUsage() bool {
	err := a.Usage.Flush(func(rows []storage.Usage) error { return a.DB.AddUsage(context.Background(), rows) })
	if err != nil {
		a.Log.Error("token usage not stored yet", "error", err)
	}
	return err == nil
}

// setupProcess prepares starting and supervising CLIProxyAPI.
func (a *App) setupProcess(ctx context.Context) error {
	var err error
	if a.cpaLog, err = logging.OpenRotating(ProxyLogPath(a.Cfg)); err != nil {
		return err
	}
	a.Proc = &process.Manager{
		Config: func() config.Process { return a.Cfg.Get().Process },
		Probe:  a.Client.Reachable,
		Load: func() string {
			v, err := a.DB.Meta(context.Background(), metaProcess)
			if err != nil {
				a.Log.Error("cannot read process ownership", "error", err)
			}
			return v
		},
		Store: func(v string) {
			if err := a.DB.SetMeta(context.Background(), metaProcess, v); err != nil {
				a.Log.Error("cannot store process ownership", "error", err)
			}
		},
		Ready:   a.Sched.Wake,
		Event:   func(l slog.Level, kind, msg string) { a.Engine.Event(ctx, l, kind, "", msg) },
		Output:  a.cpaLog,
		Backoff: 2 * time.Second,
	}
	return nil
}

// Stop asks Run to return.
func (a *App) Stop() {
	if a.stop != nil {
		a.stop()
	}
}

func (a *App) prune(ctx context.Context) {
	if time.Since(a.lastPrune) < 24*time.Hour {
		return
	}
	a.lastPrune = time.Now()
	n, err := a.DB.Prune(ctx, time.Now().AddDate(0, 0, -a.Cfg.Get().Storage.RetentionDays))
	if err != nil {
		a.Log.Error("history cleanup failed", "error", err)
	} else if n > 0 {
		a.Log.Info("old history removed", "rows", n)
	}
}

// DashboardURL is empty while the dashboard is not running.
func (a *App) DashboardURL() string {
	a.dashMu.Lock()
	defer a.dashMu.Unlock()
	if a.dashSrv == nil {
		return ""
	}
	return "http://" + a.dashAddr
}

// loginTTL is how long an unused dashboard link stays valid.
const loginTTL = 10 * time.Minute

// DashboardLink starts the dashboard if needed and returns a link that signs
// in one browser once. Loopback ports are reachable by every user of this PC,
// so the key is only ever handed out over the authenticated control channel.
func (a *App) DashboardLink() (string, error) {
	if _, err := a.StartDashboard(); err != nil {
		return "", err
	}
	a.dashMu.Lock()
	defer a.dashMu.Unlock()
	if a.dashSrv == nil {
		return "", errors.New("the dashboard was stopped")
	}
	now := time.Now()
	for k, expires := range a.dashKeys {
		if now.After(expires) {
			delete(a.dashKeys, k)
		}
	}
	key := security.NewToken()
	a.dashKeys[key] = now.Add(loginTTL)
	_, port, err := net.SplitHostPort(a.dashAddr)
	if err != nil {
		return "", err
	}
	return "http://" + net.JoinHostPort(a.dashName, port) + "/login?key=" + key, nil
}

// RedeemDashboardKey reports whether key is valid, and uses it up.
func (a *App) RedeemDashboardKey(key string) bool {
	a.dashMu.Lock()
	defer a.dashMu.Unlock()
	expires, ok := a.dashKeys[key]
	delete(a.dashKeys, key)
	return ok && time.Now().Before(expires)
}

// listenLoopback claims the port on both loopback addresses. A *.localhost name
// may resolve to either, so an address left free would let another user of this
// PC wait there for the sign-in key. Only a missing IPv6 stack is tolerated.
func listenLoopback(port int) ([]net.Listener, error) {
	p := strconv.Itoa(port)
	v4, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", p))
	if err != nil {
		return nil, err
	}
	v6, err := net.Listen("tcp6", net.JoinHostPort("::1", p))
	switch {
	case err == nil:
		return []net.Listener{v4, v6}, nil
	case errors.Is(err, windows.WSAEADDRNOTAVAIL), errors.Is(err, windows.WSAEAFNOSUPPORT):
		return []net.Listener{v4}, nil
	}
	v4.Close()
	return nil, fmt.Errorf("another program may be using the dashboard port: %w", err)
}

// StartDashboard serves the web UI. It is idempotent.
func (a *App) StartDashboard() (string, error) {
	a.dashMu.Lock()
	defer a.dashMu.Unlock()
	if a.dashSrv != nil {
		return "http://" + a.dashAddr, nil
	}
	if a.DashboardHandler == nil {
		return "", errors.New("this build has no dashboard")
	}
	d := a.Cfg.Get().Dashboard
	// Browsers share cookies between all ports of one host. A name nobody else
	// knows keeps the session cookie away from other services on this PC.
	name := "cpaqm-" + security.NewToken()[:16] + ".localhost"
	handler, err := a.DashboardHandler(a, name)
	if err != nil {
		return "", err
	}
	addr := net.JoinHostPort(d.Host, strconv.Itoa(d.Port))
	listeners, err := listenLoopback(d.Port)
	if err != nil {
		return "", err
	}
	srv := &http.Server{
		Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 60 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 32 << 10,
	}
	a.dashSrv, a.dashAddr, a.dashName, a.dashKeys = srv, addr, name, map[string]time.Time{}
	for _, ln := range listeners {
		go func() {
			if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
				a.Log.Error("dashboard stopped unexpectedly", "error", err)
				// Give up both addresses together, see listenLoopback.
				srv.Close()
				a.dashMu.Lock()
				defer a.dashMu.Unlock()
				if a.dashSrv == srv {
					a.dashSrv, a.dashKeys = nil, nil
				}
			}
		}()
	}
	a.Log.Info("dashboard started", "url", "http://"+addr)
	return "http://" + addr, nil
}

// StopDashboard stops only the web UI; monitoring is unaffected.
func (a *App) StopDashboard() {
	a.dashMu.Lock()
	srv := a.dashSrv
	a.dashSrv, a.dashKeys = nil, nil
	a.dashMu.Unlock()
	if srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if srv.Shutdown(ctx) != nil {
		srv.Close()
	}
	a.Log.Info("dashboard stopped")
}

func (a *App) applyDashboard(prev, next config.Dashboard) {
	time.Sleep(300 * time.Millisecond) // let the triggering response finish
	was := a.DashboardURL() != ""
	moved := prev.Host != next.Host || prev.Port != next.Port
	if was && (moved || (prev.Enabled && !next.Enabled)) {
		a.StopDashboard()
	}
	if (was && moved && (next.Enabled || !prev.Enabled)) || (!prev.Enabled && next.Enabled) {
		if _, err := a.StartDashboard(); err != nil {
			a.Log.Error("dashboard not started", "error", err)
		}
	}
}

// Counts summarises the present accounts.
type Counts struct {
	Total       int `json:"total"`
	Active      int `json:"active"`
	Cooldown    int `json:"cooldown"`
	Disabled    int `json:"disabled"`
	Problem     int `json:"problem"`
	Approaching int `json:"approaching"`
}

// BalanceStatus tells which account is used first while balancing is on.
type BalanceStatus struct {
	Enabled bool   `json:"enabled"`
	MinGap  int    `json:"min_gap"`
	MainID  string `json:"main_id,omitempty"`
	Main    string `json:"main,omitempty"` // display name
	// Applied means that CLIProxyAPI still has priorities set by balancing.
	Applied bool `json:"applied"`
}

// Status is the overall application status.
type Status struct {
	Running      bool             `json:"running"`
	Plugin       bool             `json:"plugin"` // runs inside CLIProxyAPI
	PID          int              `json:"pid,omitempty"`
	Version      string           `json:"version"`
	StartedAt    time.Time        `json:"started_at,omitzero"`
	MonitorOnly  bool             `json:"monitor_only"`
	ProxyURL     string           `json:"cliproxy_url"`
	ProxyVersion string           `json:"cliproxy_version,omitempty"`
	ProxyAPI     string           `json:"management_api,omitempty"`
	Sync         scheduler.Status `json:"monitoring"`
	Process      process.Status   `json:"process"`
	Accounts     Counts           `json:"accounts"`
	Balance      BalanceStatus    `json:"balance"`
	Usage        usage.Total      `json:"usage"` // all requests so far
	DashboardURL string           `json:"dashboard_url,omitempty"`
	ConfigPath   string           `json:"config_path"`
}

// Status works both in the running engine and in a one-shot CLI process.
func (a *App) Status(ctx context.Context) (Status, error) {
	cfg := a.Cfg.Get()
	s := Status{
		Version: Version, ProxyURL: cfg.CLIProxy.BaseURL, ConfigPath: a.Cfg.Path(),
		MonitorOnly: cfg.Quota.MonitorOnly || a.Engine.Observe, Process: process.Status{Mode: cfg.Process.Mode},
		Balance: BalanceStatus{Enabled: cfg.Balance.Enabled, MinGap: cfg.Balance.MinGap},
	}
	main, applied, err := a.Engine.BalanceState(ctx)
	if err != nil {
		return s, err
	}
	s.Balance.Applied = applied
	list, err := a.DB.Accounts(ctx)
	if err != nil {
		return s, err
	}
	for _, acc := range list {
		if acc.LastSuccessAt.After(s.Sync.LastSyncAt) {
			s.Sync.LastSyncAt = acc.LastSuccessAt
		}
		if !acc.Present {
			continue
		}
		if acc.ID == main && s.Balance.Enabled {
			s.Balance.MainID, s.Balance.Main = acc.ID, acc.DisplayName()
		}
		s.Accounts.Total++
		switch {
		case acc.State == storage.Active:
			s.Accounts.Active++
		case acc.State.Cooldown():
			s.Accounts.Cooldown++
		case acc.RemoteDisabled:
			s.Accounts.Disabled++
		default:
			s.Accounts.Problem++
		}
		if !acc.RemoteDisabled && quota.Approaching(quota.Effective(cfg.Quota, acc.Overrides), quota.LastUsage(acc)) {
			s.Accounts.Approaching++
		}
	}
	rows, err := a.DB.Usage(ctx, storage.Filter{})
	if err != nil {
		return s, err
	}
	s.Usage = usage.Sum(rows)
	if a.running {
		s.Running, s.PID, s.StartedAt = true, os.Getpid(), a.started
		s.Sync = a.Sched.Status()
		s.Plugin = a.embedded
		if a.Proc != nil {
			s.Process = a.Proc.Status()
		} else {
			s.Process = process.Status{Mode: "plugin"}
		}
		s.ProxyAPI, s.ProxyVersion = a.Client.Info()
		s.DashboardURL = a.DashboardURL()
	}
	return s, nil
}

// ErrAmbiguous is returned when a short account reference matches several.
var ErrAmbiguous = errors.New("matches more than one account; use the full ID")

// Resolve finds an account by ID, file name, e-mail or a unique part of them.
func (a *App) Resolve(ctx context.Context, ref string) (storage.Account, error) {
	list, err := a.DB.Accounts(ctx)
	if err != nil {
		return storage.Account{}, err
	}
	ref = strings.TrimSpace(ref)
	for _, acc := range list {
		if acc.ID == ref {
			return acc, nil
		}
	}
	var exact, partial []storage.Account
	for _, acc := range list {
		if strings.EqualFold(acc.Name, ref) || strings.EqualFold(acc.Email, ref) {
			exact = append(exact, acc)
		} else if ref != "" && strings.Contains(strings.ToLower(acc.ID+"\n"+acc.Name+"\n"+acc.Email), strings.ToLower(ref)) {
			partial = append(partial, acc)
		}
	}
	if len(exact) == 0 {
		exact = partial
	}
	switch len(exact) {
	case 0:
		return storage.Account{}, fmt.Errorf("%q: %w", ref, storage.ErrNotFound)
	case 1:
		return exact[0], nil
	}
	return storage.Account{}, fmt.Errorf("%q %w", ref, ErrAmbiguous)
}

// AccountAction runs a user-requested state change.
func (a *App) AccountAction(ctx context.Context, id, action string) error {
	switch action {
	case "enable":
		return a.Engine.Enable(ctx, id)
	case "disable":
		return a.Engine.Disable(ctx, id)
	case "adopt":
		if err := a.Engine.Adopt(ctx, id); err != nil {
			return err
		}
		a.Sched.Wake()
		return nil
	}
	return fmt.Errorf("unknown account action %q", action)
}

// SetOverrides validates and stores per-account settings, then re-evaluates.
func (a *App) SetOverrides(ctx context.Context, id string, o storage.Overrides) error {
	if err := quota.ValidateOverrides(o); err != nil {
		return err
	}
	if err := a.DB.SaveOverrides(ctx, id, o); err != nil {
		return err
	}
	a.Engine.Event(ctx, slog.LevelInfo, "account.settings", id, "account settings changed")
	a.Sched.Changed()
	return nil
}

// Poll requests an immediate cycle and clears a remembered key rejection.
func (a *App) Poll() {
	a.Client.AllowRetry()
	a.Sched.Wake()
}
