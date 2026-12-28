// Package cli implements the command line, the primary interface.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/sys/windows"

	"cpa-quota-manager/internal/app"
	"cpa-quota-manager/internal/config"
	"cpa-quota-manager/internal/logging"
	"cpa-quota-manager/internal/process"
	"cpa-quota-manager/internal/quota"
	"cpa-quota-manager/internal/storage"
	tokens "cpa-quota-manager/internal/usage"
	"cpa-quota-manager/internal/web"
)

const usage = `CPA Quota Manager - Claude quota management for CLIProxyAPI

Usage: cpa-quota-manager <command> [options]

  start [--background] [--monitor-only] [--dashboard]
                              Run the monitoring engine
  stop                        Stop the running engine gracefully
  status                      Engine, connection and account summary
  accounts                    List accounts
  accounts show <account>     Details and effective limits
  accounts enable <account>   Enable (suspends enforcement until reset if over a limit)
  accounts disable <account>  Disable until you enable it again
  accounts adopt <account>    Let Quota Manager reactivate an account it did not disable
  accounts set <account> [--monitor on|off|inherit] [--five N|inherit]
           [--seven N|inherit] [--mode or|and|inherit]
           [--release all_clear|policy|inherit]
  accounts reset <account>    Restore the global settings
  quota [--refresh]           5-hour and 7-day usage
  config                      Show the configuration
  config path | validate      Print the file location | check the file
  config set <name> <value>   e.g. config set quota.five_hour.threshold 55
  config set-key              Store the management key (reads it from the prompt or stdin)
  logs [-n N] [--events | --transitions]
  dashboard [stop]            Start the web dashboard and print its access link, or stop it
  autostart [enable|disable]  Start at Windows logon
  version

Global options: --config <file>  --json
An <account> is an ID, file name, e-mail address or any unique part of one.
`

// errUsage marks mistakes in how a command was called (exit code 2).
var errUsage = errors.New("usage error")

type cmd struct {
	out, errOut io.Writer
	in          *os.File
	cfgPath     string
	json        bool
	cfg         *config.Manager
}

// Main runs one command and returns the process exit code.
func Main(args []string) int {
	c := &cmd{out: os.Stdout, errOut: os.Stderr, in: os.Stdin}
	err := c.run(args)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage):
		fmt.Fprintf(c.errOut, "%v\nRun `cpa-quota-manager help` for usage.\n", err)
		return 2
	}
	if c.json {
		_ = json.NewEncoder(c.out).Encode(map[string]string{"error": err.Error()})
	} else {
		fmt.Fprintln(c.errOut, "Error:", err)
	}
	return 1
}

// parse accepts options before, between and after positional arguments.
func (c *cmd) parse(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.cfgPath, "config", c.cfgPath, "")
	fs.BoolVar(&c.json, "json", c.json, "")
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprint(c.out, usage)
				return nil, err
			}
			return nil, fmt.Errorf("%w: %v", errUsage, err)
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func (c *cmd) run(args []string) error {
	if len(args) == 2 && args[0] == process.BreakHelper {
		return process.SendBreak(args[1])
	}
	// Global options may precede the command.
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		switch {
		case args[0] == "--json" || args[0] == "-json":
			c.json, args = true, args[1:]
		case (args[0] == "--config" || args[0] == "-config") && len(args) > 1:
			c.cfgPath, args = args[1], args[2:]
		case args[0] == "-h" || args[0] == "--help":
			fmt.Fprint(c.out, usage)
			return nil
		default:
			return fmt.Errorf("%w: unknown option %s", errUsage, args[0])
		}
	}
	if len(args) == 0 {
		fmt.Fprint(c.out, usage)
		return nil
	}
	name, args := args[0], args[1:]
	commands := map[string]func([]string) error{
		"start": c.start, "stop": c.stop, "status": c.status, "accounts": c.accounts, "quota": c.quota,
		"config": c.config, "logs": c.logs, "dashboard": c.dashboard, "autostart": c.autostart, "version": c.version,
	}
	if name == "help" {
		fmt.Fprint(c.out, usage)
		return nil
	}
	f, ok := commands[name]
	if !ok {
		return fmt.Errorf("%w: unknown command %q", errUsage, name)
	}
	return f(args)
}

func (c *cmd) open() error {
	if c.cfgPath == "" {
		c.cfgPath = config.DefaultPath()
	}
	var err error
	c.cfg, err = config.Open(c.cfgPath)
	return err
}

func (c *cmd) emit(v any, text func()) error {
	if c.json {
		enc := json.NewEncoder(c.out)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	text()
	return nil
}

func (c *cmd) done(msg string) error {
	return c.emit(map[string]any{"ok": true, "message": msg}, func() { fmt.Fprintln(c.out, msg) })
}

// withApp opens the core for a one-shot command.
func (c *cmd) withApp(f func(context.Context, *app.App) error) error {
	a, err := app.Open(c.cfg, nil)
	if err != nil {
		return err
	}
	defer a.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return f(ctx, a)
}

// exclusive runs f while holding the engine lock, so a one-shot change cannot
// race with an engine that is starting.
func (c *cmd) exclusive(f func(context.Context, *app.App) error) error {
	release, ok, err := app.Lock(c.cfg)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("another Quota Manager instance is starting or stopping; try again in a moment")
	}
	defer release()
	return c.withApp(f)
}

func (c *cmd) start(args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	background := fs.Bool("background", false, "")
	var opt app.Options
	fs.BoolVar(&opt.MonitorOnly, "monitor-only", false, "")
	fs.BoolVar(&opt.Dashboard, "dashboard", false, "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, pos[0])
	}
	if err := c.open(); err != nil {
		return err
	}
	if r, err := app.Connect(c.cfg); err == nil {
		return c.done(fmt.Sprintf("Quota Manager is already running (process %d).", r.PID()))
	}
	if *background {
		return c.startBackground(opt)
	}
	release, ok, err := app.Lock(c.cfg)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("another Quota Manager instance is already using this data folder")
	}
	defer release()
	var console io.Writer
	if _, err := os.Stdout.Stat(); err == nil {
		console = os.Stdout
	}
	a, err := app.Open(c.cfg, console)
	if err != nil {
		return err
	}
	defer a.Close()
	a.DashboardHandler = web.Handler
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return a.Run(ctx, opt)
}

func (c *cmd) startBackground(opt app.Options) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"start", "--config", c.cfg.Path()}
	if opt.MonitorOnly {
		args = append(args, "--monitor-only")
	}
	if opt.Dashboard {
		args = append(args, "--dashboard")
	}
	// Some terminals put everything they start into a job that is killed when
	// the tab closes. Leave that job where it allows it.
	var child *exec.Cmd
	for _, extra := range []uint32{windows.CREATE_BREAKAWAY_FROM_JOB, 0} {
		child = exec.Command(exe, args...)
		child.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP | extra}
		if err = child.Start(); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			break
		}
	}
	if err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- child.Wait() }()
	deadline := time.After(20 * time.Second)
	for {
		if r, err := app.Connect(c.cfg); err == nil {
			msg := fmt.Sprintf("Quota Manager is running in the background (process %d).", r.PID())
			if opt.Dashboard {
				if url, err := r.StartDashboard(); err == nil {
					msg += "\nDashboard: " + url
				} else {
					msg += "\nThe dashboard could not be started: " + err.Error()
				}
			}
			return c.done(msg)
		}
		select {
		case <-exited:
			return fmt.Errorf("the background process ended during startup; see %s", app.LogPath(c.cfg))
		case <-deadline:
			return fmt.Errorf("the background process did not become ready; see %s", app.LogPath(c.cfg))
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func (c *cmd) stop(args []string) error {
	if _, err := c.parse(flag.NewFlagSet("stop", flag.ContinueOnError), args); err != nil {
		return err
	}
	if err := c.open(); err != nil {
		return err
	}
	r, err := app.Connect(c.cfg)
	if errors.Is(err, app.ErrNotRunning) {
		return c.done("Quota Manager is not running.")
	}
	if err != nil {
		return err
	}
	if err := r.Stop(); err != nil {
		return err
	}
	// The lock disappears only after all workers have finished.
	for deadline := time.Now().Add(75 * time.Second); time.Now().Before(deadline); time.Sleep(150 * time.Millisecond) {
		release, ok, err := app.Lock(c.cfg)
		if err != nil {
			return err
		}
		if ok {
			release()
			return c.done("Quota Manager stopped. Account states are preserved.")
		}
	}
	return errors.New("Quota Manager is still finishing its work; check the log")
}

func (c *cmd) currentStatus() (app.Status, error) {
	r, err := app.Connect(c.cfg)
	if err == nil {
		return r.Status()
	}
	if !errors.Is(err, app.ErrNotRunning) {
		return app.Status{}, err
	}
	var s app.Status
	err = c.withApp(func(ctx context.Context, a *app.App) error {
		s, err = a.Status(ctx)
		return err
	})
	return s, err
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Until(t).Round(time.Second)
	stamp := t.Local().Format("2006-01-02 15:04:05")
	if d == 0 {
		return stamp + " (now)"
	}
	if d > 0 {
		return fmt.Sprintf("%s (in %s)", stamp, d)
	}
	return fmt.Sprintf("%s (%s ago)", stamp, -d)
}

func (c *cmd) status(args []string) error {
	if _, err := c.parse(flag.NewFlagSet("status", flag.ContinueOnError), args); err != nil {
		return err
	}
	if err := c.open(); err != nil {
		return err
	}
	s, err := c.currentStatus()
	if err != nil {
		return err
	}
	return c.emit(s, func() {
		w := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
		defer w.Flush()
		row := func(k, v string) { fmt.Fprintf(w, "%s\t%s\n", k, v) }
		if s.Running {
			row("Quota Manager", fmt.Sprintf("running (process %d, since %s)", s.PID, s.StartedAt.Local().Format("2006-01-02 15:04:05")))
		} else {
			row("Quota Manager", "not running")
		}
		if s.MonitorOnly {
			row("Enforcement", "monitor only - accounts are never changed")
		} else {
			row("Enforcement", "on")
		}
		switch b := s.Balance; {
		case !b.Enabled && b.Applied:
			row("Balancing", "off - the original priorities are not restored yet")
		case !b.Enabled:
			row("Balancing", "off")
		case b.Main == "":
			row("Balancing", "on - waiting for the first check")
		default:
			row("Balancing", fmt.Sprintf("on - %s is used first; switches at a gap of %d points", b.Main, b.MinGap))
		}
		conn := "unknown (engine not running)"
		if s.Running {
			conn = "disconnected"
			if s.Sync.Connected {
				conn = fmt.Sprintf("connected (version %s, Management API %s)", s.ProxyVersion, s.ProxyAPI)
			}
		}
		row("CLIProxyAPI", s.ProxyURL+" "+conn)
		if s.Sync.LastError != "" {
			row("Last problem", strings.ReplaceAll(s.Sync.LastError, "\n", "; "))
		}
		proc := s.Process.Mode
		if s.Process.State != "" {
			proc += ", " + s.Process.State
		}
		if s.Process.Owned {
			proc += fmt.Sprintf(" (process %d, started by Quota Manager)", s.Process.PID)
		}
		if s.Plugin {
			proc = "plugin inside CLIProxyAPI (accounts are skipped, not disabled)"
		}
		row("Process mode", proc)
		n := s.Accounts
		row("Accounts", fmt.Sprintf("%d total: %d active, %d cooldown, %d disabled, %d unknown/error; %d approaching a limit", n.Total, n.Active, n.Cooldown, n.Disabled, n.Problem, n.Approaching))
		spent := "none counted yet"
		if u := s.Usage; u.Tokens > 0 {
			spent = fmt.Sprintf("%s since %s, worth %s at API prices", tokens.Short(u.Tokens), u.Since.Local().Format("2006-01-02"), tokens.USD(u.Cost))
			if u.Unpriced > 0 {
				spent += fmt.Sprintf(" (%s tokens of models without a known price are not in it)", tokens.Short(u.Unpriced))
			}
		}
		row("Tokens", spent)
		row("Last sync", ago(s.Sync.LastSyncAt))
		if s.Running {
			row("Next check", ago(s.Sync.NextAt))
		}
		if s.DashboardURL != "" {
			row("Dashboard", s.DashboardURL)
		}
		row("Configuration", s.ConfigPath)
	})
}

func pct(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.1f%%", *v)
}

func clock(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("01-02 15:04")
}

func (c *cmd) accounts(args []string) error {
	fs := flag.NewFlagSet("accounts", flag.ContinueOnError)
	monitor := fs.String("monitor", "", "")
	five := fs.String("five", "", "")
	seven := fs.String("seven", "", "")
	mode := fs.String("mode", "", "")
	release := fs.String("release", "", "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if err := c.open(); err != nil {
		return err
	}
	sub := "list"
	if len(pos) > 0 {
		sub = pos[0]
	}
	if sub == "list" {
		return c.withApp(func(ctx context.Context, a *app.App) error {
			list, err := a.DB.Accounts(ctx)
			if err != nil {
				return err
			}
			return c.emit(list, func() {
				if len(list) == 0 {
					fmt.Fprintln(c.out, "No accounts discovered yet. Run `cpa-quota-manager quota --refresh`.")
					return
				}
				w := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
				defer w.Flush()
				fmt.Fprintln(w, "ACCOUNT\tID\tSTATE\tIN ROTATION\tSETTINGS\tLAST CHECK\tREASON")
				for _, acc := range list {
					rot, set := "yes", "global"
					if acc.RemoteDisabled {
						rot = "no"
					}
					if !acc.Present {
						rot = "not listed"
					}
					if !acc.Overrides.Empty() {
						set = "custom"
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", acc.DisplayName(), acc.ID, acc.State, rot, set, clock(acc.LastCheckAt), acc.Reason)
				}
			})
		})
	}
	if len(pos) != 2 {
		return fmt.Errorf("%w: accounts %s needs exactly one account", errUsage, sub)
	}
	var acc storage.Account
	if err := c.withApp(func(ctx context.Context, a *app.App) error {
		acc, err = a.Resolve(ctx, pos[1])
		return err
	}); err != nil {
		return err
	}

	switch sub {
	case "show":
		return c.showAccount(acc)
	case "enable", "disable", "adopt":
		if r, err := app.Connect(c.cfg); err == nil {
			err = r.AccountAction(acc.ID, sub)
			if err != nil {
				return err
			}
		} else if !errors.Is(err, app.ErrNotRunning) {
			return err
		} else if err := c.exclusive(func(ctx context.Context, a *app.App) error { return a.AccountAction(ctx, acc.ID, sub) }); err != nil {
			return err
		}
		return c.done(map[string]string{"enable": "Enabled ", "disable": "Disabled ", "adopt": "Quota Manager now manages "}[sub] + acc.DisplayName() + ".")
	case "set", "reset":
		o := acc.Overrides
		if sub == "reset" {
			o = storage.Overrides{}
		} else if o, err = mergeOverrides(o, *monitor, *five, *seven, *mode, *release); err != nil {
			return err
		}
		if r, err := app.Connect(c.cfg); err == nil {
			if err := r.SetOverrides(acc.ID, o); err != nil {
				return err
			}
		} else if err := c.withApp(func(ctx context.Context, a *app.App) error { return a.SetOverrides(ctx, acc.ID, o) }); err != nil {
			return err
		}
		return c.done("Settings saved for " + acc.DisplayName() + ".")
	}
	return fmt.Errorf("%w: unknown accounts command %q", errUsage, sub)
}

func mergeOverrides(o storage.Overrides, monitor, five, seven, mode, release string) (storage.Overrides, error) {
	if monitor+five+seven+mode+release == "" {
		return o, fmt.Errorf("%w: accounts set needs at least one setting", errUsage)
	}
	switch monitor {
	case "":
	case "inherit":
		o.Monitor = nil
	case "on", "off":
		v := monitor == "on"
		o.Monitor = &v
	default:
		return o, fmt.Errorf("%w: --monitor must be on, off or inherit", errUsage)
	}
	for _, f := range []struct {
		v   string
		dst **float64
	}{{five, &o.FiveThreshold}, {seven, &o.SevenThreshold}} {
		switch f.v {
		case "":
		case "inherit":
			*f.dst = nil
		default:
			n, err := strconv.ParseFloat(f.v, 64)
			if err != nil {
				return o, fmt.Errorf("%w: %q is not a percentage", errUsage, f.v)
			}
			*f.dst = &n
		}
	}
	for _, f := range []struct {
		v   string
		dst **string
	}{{mode, &o.Mode}, {release, &o.Release}} {
		switch f.v {
		case "":
		case "inherit":
			*f.dst = nil
		default:
			v := strings.ToLower(f.v)
			*f.dst = &v
		}
	}
	return o, quota.ValidateOverrides(o)
}

func (c *cmd) showAccount(acc storage.Account) error {
	eff := quota.Effective(c.cfg.Get().Quota, acc.Overrides)
	return c.emit(map[string]any{"account": acc, "effective": eff}, func() {
		w := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
		defer w.Flush()
		row := func(k, v string) { fmt.Fprintf(w, "%s\t%s\n", k, v) }
		src := func(custom bool) string {
			if custom {
				return " (custom)"
			}
			return " (global)"
		}
		limit := func(on bool, t float64, custom bool) string {
			if !on || !eff.Monitor {
				return "off"
			}
			return fmt.Sprintf("%g%%%s", t, src(custom))
		}
		row("Account", acc.DisplayName())
		row("ID", acc.ID)
		row("Plan", acc.Plan)
		row("State", string(acc.State))
		row("Reason", acc.Reason)
		row("Previous state", string(acc.PrevState))
		row("Disabled by", string(acc.Owner))
		row("5-hour usage", pct(acc.FiveUtil)+", resets "+clock(acc.FiveReset))
		row("7-day usage", pct(acc.SevenUtil)+", resets "+clock(acc.SevenReset))
		row("5-hour limit", limit(eff.Five.Enabled, eff.Five.Threshold, acc.Overrides.FiveThreshold != nil))
		row("7-day limit", limit(eff.Seven.Enabled, eff.Seven.Threshold, acc.Overrides.SevenThreshold != nil))
		row("Mode", eff.Mode+src(acc.Overrides.Mode != nil))
		row("Cooldown release", eff.Release+src(acc.Overrides.Release != nil))
		if acc.State.Cooldown() {
			row("Cooldown since", ago(acc.CooldownStartedAt))
		}
		if acc.Override {
			row("Enforcement", "suspended by the user until "+ago(acc.OverrideUntil))
		}
		row("Last check", ago(acc.LastCheckAt))
		row("Last success", ago(acc.LastSuccessAt))
		if acc.LastError != "" {
			row("Last error", acc.LastError)
		}
	})
}

func (c *cmd) quota(args []string) error {
	fs := flag.NewFlagSet("quota", flag.ContinueOnError)
	refresh := fs.Bool("refresh", false, "")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	if err := c.open(); err != nil {
		return err
	}
	if *refresh {
		if err := c.refresh(); err != nil {
			return err
		}
	}
	return c.withApp(func(ctx context.Context, a *app.App) error {
		list, err := a.DB.Accounts(ctx)
		if err != nil {
			return err
		}
		type item struct {
			ID         string    `json:"id"`
			Account    string    `json:"account"`
			State      string    `json:"state"`
			Five       *float64  `json:"five_hour_utilization"`
			FiveLimit  float64   `json:"five_hour_threshold"`
			FiveReset  time.Time `json:"five_hour_resets_at,omitzero"`
			Seven      *float64  `json:"seven_day_utilization"`
			SevenLimit float64   `json:"seven_day_threshold"`
			SevenReset time.Time `json:"seven_day_resets_at,omitzero"`
			VerifiedAt time.Time `json:"verified_at,omitzero"`
			Error      string    `json:"error,omitempty"`
		}
		items := []item{}
		for _, acc := range list {
			if !acc.Present {
				continue
			}
			e := quota.Effective(a.Cfg.Get().Quota, acc.Overrides)
			items = append(items, item{acc.ID, acc.DisplayName(), string(acc.State), acc.FiveUtil, e.Five.Threshold, acc.FiveReset,
				acc.SevenUtil, e.Seven.Threshold, acc.SevenReset, acc.LastSuccessAt, acc.LastError})
		}
		return c.emit(items, func() {
			w := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
			defer w.Flush()
			fmt.Fprintln(w, "ACCOUNT\t5-HOUR\tLIMIT\tRESETS\t7-DAY\tLIMIT\tRESETS\tSTATE\tVERIFIED")
			for _, i := range items {
				note := clock(i.VerifiedAt)
				if i.Error != "" {
					note += " (stale: " + i.Error + ")"
				}
				fmt.Fprintf(w, "%s\t%s\t%g%%\t%s\t%s\t%g%%\t%s\t%s\t%s\n", i.Account, pct(i.Five), i.FiveLimit, clock(i.FiveReset), pct(i.Seven), i.SevenLimit, clock(i.SevenReset), i.State, note)
			}
		})
	})
}

// refresh updates usage now. Without a running engine it only observes.
func (c *cmd) refresh() error {
	if r, err := app.Connect(c.cfg); err == nil {
		before, err := r.Status()
		if err != nil {
			return err
		}
		if err := r.Poll(); err != nil {
			return err
		}
		for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			s, err := r.Status()
			if err != nil {
				return err
			}
			if s.Sync.LastAttemptAt.After(before.Sync.LastAttemptAt) {
				if !s.Sync.Connected {
					return errors.New(s.Sync.LastError)
				}
				return nil
			}
		}
		return errors.New("the check did not finish in time")
	}
	return c.exclusive(func(ctx context.Context, a *app.App) error {
		a.Engine.Observe = true
		res, err := a.Engine.Cycle(ctx)
		if err != nil && res.Accounts > 0 {
			fmt.Fprintln(c.errOut, "Warning:", err)
			return nil
		}
		return err
	})
}

func (c *cmd) config(args []string) error {
	pos, err := c.parse(flag.NewFlagSet("config", flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	if err := c.open(); err != nil {
		return err
	}
	sub := "show"
	if len(pos) > 0 {
		sub = pos[0]
	}
	switch {
	case sub == "show" && len(pos) <= 1:
		c.json = true // the file is JSON; so is its display
		return c.emit(c.cfg.Get().Redacted(), nil)
	case sub == "path" && len(pos) == 1:
		return c.emit(map[string]string{"path": c.cfg.Path()}, func() { fmt.Fprintln(c.out, c.cfg.Path()) })
	case sub == "validate" && len(pos) == 1:
		return c.done("Configuration is valid: " + c.cfg.Path())
	case sub == "set" && len(pos) == 3:
		if err := c.cfg.SetPath(pos[1], pos[2]); err != nil {
			return err
		}
		return c.applied("Saved " + pos[1] + ".")
	case sub == "set-key" && len(pos) == 1:
		key, err := c.readSecret("CLIProxyAPI management key: ")
		if err != nil {
			return err
		}
		if key == "" {
			return errors.New("no key was entered")
		}
		if err := c.cfg.SetManagementKey(key); err != nil {
			return err
		}
		return c.applied("Management key stored, encrypted for your Windows account.")
	}
	return fmt.Errorf("%w: unknown config command", errUsage)
}

func (c *cmd) applied(msg string) error {
	if r, err := app.Connect(c.cfg); err == nil {
		if err := r.Reload(); err != nil {
			return err
		}
		msg += " The running engine uses it now."
	}
	return c.done(msg)
}

// readSecret reads one line without echoing it when stdin is a console.
func (c *cmd) readSecret(prompt string) (string, error) {
	h := windows.Handle(c.in.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) == nil {
		fmt.Fprint(c.errOut, prompt)
		if err := windows.SetConsoleMode(h, mode&^windows.ENABLE_ECHO_INPUT|windows.ENABLE_LINE_INPUT|windows.ENABLE_PROCESSED_INPUT); err != nil {
			return "", err
		}
		defer func() {
			_ = windows.SetConsoleMode(h, mode)
			fmt.Fprintln(c.errOut)
		}()
	}
	line, err := bufio.NewReader(io.LimitReader(c.in, 4096)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(strings.TrimPrefix(line, "\ufeff")), nil
}

func (c *cmd) logs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	n := fs.Int("n", 40, "")
	events := fs.Bool("events", false, "")
	trans := fs.Bool("transitions", false, "")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	if *n < 1 {
		return fmt.Errorf("%w: -n must be positive", errUsage)
	}
	if err := c.open(); err != nil {
		return err
	}
	stamp := func(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05") }
	return c.withApp(func(ctx context.Context, a *app.App) error {
		ts, err := a.DB.Transitions(ctx, storage.Filter{Limit: *n})
		if err != nil {
			return err
		}
		showTrans := func() {
			for i := len(ts) - 1; i >= 0; i-- {
				t := ts[i]
				fmt.Fprintf(c.out, "%s  %s  %s -> %s  [%s] %s\n", stamp(t.At), t.AccountID, t.From, t.To, t.Actor, t.Reason)
			}
		}
		if *trans {
			return c.emit(ts, showTrans)
		}
		if *events {
			list, err := a.DB.Events(ctx, storage.Filter{Limit: *n})
			if err != nil {
				return err
			}
			return c.emit(list, func() {
				for i := len(list) - 1; i >= 0; i-- {
					e := list[i]
					fmt.Fprintf(c.out, "%s  %-5s  %-24s  %s  %s\n", stamp(e.At), e.Level, e.Kind, e.AccountID, e.Message)
				}
			})
		}
		lines, err := logging.Tail(app.LogPath(c.cfg), *n)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return c.emit(map[string]any{"log": lines, "transitions": ts}, func() {
			fmt.Fprintln(c.out, "Application log:", app.LogPath(c.cfg))
			for _, l := range lines {
				fmt.Fprintln(c.out, l)
			}
			fmt.Fprintln(c.out, "\nAccount state transitions:")
			showTrans()
		})
	})
}

func (c *cmd) dashboard(args []string) error {
	pos, err := c.parse(flag.NewFlagSet("dashboard", flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	if err := c.open(); err != nil {
		return err
	}
	r, err := app.Connect(c.cfg)
	if errors.Is(err, app.ErrNotRunning) {
		return errors.New("the engine is not running; use `cpa-quota-manager start --background --dashboard`")
	}
	if err != nil {
		return err
	}
	if len(pos) == 1 && pos[0] == "stop" {
		if err := r.StopDashboard(); err != nil {
			return err
		}
		return c.done("Dashboard stopped. Monitoring continues.")
	}
	if len(pos) > 0 && pos[0] != "start" {
		return fmt.Errorf("%w: unknown dashboard command %q", errUsage, pos[0])
	}
	url, err := r.StartDashboard()
	if err != nil {
		return err
	}
	return c.emit(map[string]string{"url": url}, func() { fmt.Fprintln(c.out, "Dashboard:", url) })
}

func (c *cmd) autostart(args []string) error {
	pos, err := c.parse(flag.NewFlagSet("autostart", flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	if err := c.open(); err != nil {
		return err
	}
	sub := "status"
	if len(pos) > 0 {
		sub = pos[0]
	}
	switch sub {
	case "enable":
		how, err := app.DefaultAutostart.Enable(c.cfg.Path())
		if err != nil {
			return err
		}
		return c.done("Autostart enabled through " + how + ".")
	case "disable":
		if err := app.DefaultAutostart.Disable(); err != nil {
			return err
		}
		return c.done("Autostart disabled.")
	case "status":
		how := app.DefaultAutostart.Status()
		return c.emit(map[string]any{"enabled": how != "", "mechanism": how}, func() {
			if how == "" {
				fmt.Fprintln(c.out, "Autostart is off.")
			} else {
				fmt.Fprintln(c.out, "Autostart is on through "+how+".")
			}
		})
	}
	return fmt.Errorf("%w: unknown autostart command %q", errUsage, sub)
}

func (c *cmd) version(args []string) error {
	if _, err := c.parse(flag.NewFlagSet("version", flag.ContinueOnError), args); err != nil {
		return err
	}
	return c.emit(map[string]string{"version": app.Version}, func() { fmt.Fprintln(c.out, "cpa-quota-manager", app.Version) })
}
