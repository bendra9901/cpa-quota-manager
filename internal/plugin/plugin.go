// Package plugin runs Quota Manager inside CLIProxyAPI. It speaks the plugin
// protocol (ABI 1, JSON messages) without any C, so it can be tested alone; the
// exported C functions live in cmd/cpa-quota-manager-plugin.
//
// CLIProxyAPI asks the plugin before it picks an account for a request. The
// plugin answers with the accounts to skip and leaves the choice among the
// others to CLIProxyAPI. No account is changed and no OAuth token is read.
// After each request it reports the tokens used, which the plugin adds up.
package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"

	"cpa-quota-manager/internal/app"
	"cpa-quota-manager/internal/config"
	"cpa-quota-manager/internal/usage"
	"cpa-quota-manager/internal/web"
)

// ID is the plugin's key under plugins.configs, taken from the DLL file name.
const ID = "cpa-quota-manager"

// MethodPick is called for every request, so it never waits for anything.
const MethodPick = "scheduler.pick"

// methodUsage reports the tokens of a finished request.
const methodUsage = "usage.handle"

const (
	// schema is the oldest message version known to support skipping accounts.
	schema = 10
	// startWait bounds how long loading may hold up CLIProxyAPI.
	startWait = 5 * time.Second
	stopWait  = 10 * time.Second
	retry     = 5 * time.Second
)

// Plugin is the state of one loaded plugin library.
type Plugin struct {
	// Log writes one line to CLIProxyAPI's own log.
	Log func(level, msg string)

	pick  atomic.Pointer[[]byte] // complete answer to MethodPick
	usage *usage.Buffer          // outlives the engine

	mu   sync.Mutex // one lifecycle change at a time
	path string
	stop context.CancelFunc
	done chan struct{}
}

func New(log func(level, msg string)) *Plugin {
	p := &Plugin{Log: log, usage: usage.NewBuffer()}
	p.skip(nil)
	return p
}

type failure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (f *failure) Error() string { return f.Message }

func ok(v any) []byte {
	raw, err := json.Marshal(map[string]any{"ok": true, "result": v})
	if err != nil {
		return fail(err)
	}
	return raw
}

func fail(err error) []byte {
	var f *failure
	if !errors.As(err, &f) {
		f = &failure{"plugin_error", err.Error()}
	}
	raw, _ := json.Marshal(map[string]any{"ok": false, "error": f})
	return raw
}

// Call answers one message from CLIProxyAPI. It never panics.
func (p *Plugin) Call(method string, request []byte) (response []byte) {
	defer func() {
		if r := recover(); r != nil {
			response = fail(fmt.Errorf("internal error: %v", r))
		}
	}()
	switch method {
	case MethodPick:
		return *p.pick.Load()
	case methodUsage:
		u, found, err := usage.Parse(request)
		if err != nil {
			return fail(err)
		}
		if found {
			p.usage.Add(u)
		}
		return ok(struct{}{})
	case "plugin.register", "plugin.reconfigure":
		if err := p.configure(request); err != nil {
			return fail(err)
		}
		return ok(registration())
	case "plugin.quiesce", "plugin.shutdown":
		p.Stop()
		return ok(struct{}{})
	}
	return fail(&failure{"unknown_method", "unknown method: " + method})
}

func registration() any {
	return map[string]any{
		"schema_version": schema,
		"metadata": map[string]any{
			"Name": "CPA Quota Manager", "Version": app.Version, "Author": "bendra9901",
			"GitHubRepository": "https://github.com/bendra9901/cpa-quota-manager",
			"ConfigFields": []map[string]any{{
				"Name": "config_file", "Type": "string",
				"Description": "Full path of Quota Manager's config.json. Empty: the file in %LOCALAPPDATA%\\CPAQuotaManager.",
			}},
		},
		"capabilities": map[string]bool{"scheduler": true, "usage_plugin": true},
	}
}

func (p *Plugin) configure(request []byte) error {
	var in struct {
		ConfigYAML    []byte `json:"config_yaml"`
		SchemaVersion int    `json:"schema_version"`
	}
	if err := json.Unmarshal(request, &in); err != nil {
		return fmt.Errorf("read the plugin configuration: %w", err)
	}
	if in.SchemaVersion < schema {
		return fmt.Errorf("this CLIProxyAPI is too old for the plugin (plugin schema %d, %d needed)", in.SchemaVersion, schema)
	}
	var set struct {
		ConfigFile string `yaml:"config_file"`
	}
	if err := yaml.Unmarshal(in.ConfigYAML, &set); err != nil {
		return fmt.Errorf("read the plugin configuration: %w", err)
	}
	path := set.ConfigFile
	if path == "" {
		path = config.UserPath()
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("config_file must be a full path (got %q)", path)
	}
	p.start(filepath.Clean(path))
	return nil
}

// skip publishes the accounts CLIProxyAPI must not pick.
func (p *Plugin) skip(ids []string) {
	if ids == nil {
		ids = []string{}
	}
	raw := ok(map[string]any{"handled": false, "exclude_candidates": ids})
	p.pick.Store(&raw)
}

// start runs the engine for one configuration file. Repeated calls with the
// same file change nothing: CLIProxyAPI sends one for each edit of its config.
func (p *Plugin) start(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stop != nil {
		if p.path == path {
			return
		}
		p.halt()
	}
	ctx, cancel := context.WithCancel(context.Background())
	first, done := make(chan struct{}), make(chan struct{})
	p.path, p.stop, p.done = path, cancel, done
	go p.run(ctx, path, sync.OnceFunc(func() { close(first) }), done)
	// Wait for the stored list of accounts, so that not even the first request
	// after a restart reaches an account over its limit.
	select {
	case <-first:
	case <-time.After(startWait):
	}
}

// Stop ends the engine. A later register message starts it again.
func (p *Plugin) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.halt()
}

func (p *Plugin) halt() {
	if p.stop == nil {
		return
	}
	p.stop()
	select {
	case <-p.done:
	case <-time.After(stopWait):
		p.Log("warn", "Quota Manager is still finishing its work")
	}
	p.stop = nil
}

// run keeps the engine alive until ctx ends. ready is called once the first
// attempt has either restored the skipped accounts or failed.
func (p *Plugin) run(ctx context.Context, path string, ready func(), done chan<- struct{}) {
	defer close(done)
	last := ""
	for {
		err := p.session(ctx, path, ready)
		ready()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("the engine ended unexpectedly")
		}
		if err.Error() != last {
			last = err.Error()
			p.Log("error", "Quota Manager is not active, trying again every few seconds: "+last)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}

func (p *Plugin) session(ctx context.Context, path string, ready func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("internal error: %v", r)
		}
	}()
	cfg, err := config.Open(path)
	if err != nil {
		return err
	}
	release, free, err := app.Lock(cfg)
	if err != nil {
		return err
	}
	if !free {
		p.skip(nil) // the other instance disables accounts itself
		return errors.New("the standalone Quota Manager is running; stop it with `cpa-quota-manager stop`")
	}
	defer release()
	a, err := app.Open(cfg, nil)
	if err != nil {
		return err
	}
	defer a.Close()
	a.DashboardHandler, a.Usage = web.Handler, p.usage
	a.Embed(p.skip)
	ready()
	p.Log("info", fmt.Sprintf("Quota Manager %s is active; settings: %s; log: %s", app.Version, cfg.Path(), app.LogPath(cfg)))
	return a.Run(ctx, app.Options{})
}
