// Package config loads, validates and live-updates the JSON configuration file.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"cpa-quota-manager/internal/security"
)

const (
	ModeOR  = "or"
	ModeAND = "and"

	// ReleaseAllClear keeps an account cooling down until every enabled window is
	// verified below its threshold. ReleasePolicy releases it as soon as the
	// enforcement mode would no longer disable it. They only differ in AND mode.
	ReleaseAllClear = "all_clear"
	ReleasePolicy   = "policy"

	ProcessManaged    = "managed"
	ProcessStandalone = "standalone"

	// EnvManagementKey overrides the stored key, e.g. for a one-off check.
	EnvManagementKey = "CPAQM_MANAGEMENT_KEY"
)

type Config struct {
	CLIProxy  CLIProxy  `json:"cliproxy"`
	Process   Process   `json:"process"`
	Quota     Quota     `json:"quota"`
	Balance   Balance   `json:"balance"`
	Dashboard Dashboard `json:"dashboard"`
	Storage   Storage   `json:"storage"`
	Logging   Logging   `json:"logging"`
}

type CLIProxy struct {
	BaseURL string `json:"base_url"`
	// ManagementKey is always DPAPI-protected at rest. A plaintext value typed
	// into the file is encrypted in place the next time the file is loaded.
	ManagementKey         string `json:"management_key"`
	RequestTimeoutSeconds int    `json:"request_timeout_seconds"`
}

type Process struct {
	Mode                     string   `json:"mode"`
	ExecutablePath           string   `json:"executable_path"`
	WorkingDirectory         string   `json:"working_directory"`
	Arguments                []string `json:"arguments"`
	AutoStart                bool     `json:"auto_start"`
	AutoRestart              bool     `json:"auto_restart"`
	MaxRestartAttempts       int      `json:"max_restart_attempts"`
	StartupTimeoutSeconds    int      `json:"startup_timeout_seconds"`
	StopManagedProcessOnExit bool     `json:"stop_managed_process_on_exit"`
}

type Window struct {
	Enabled   bool    `json:"enabled"`
	Threshold float64 `json:"threshold"`
}

type Quota struct {
	FiveHour              Window `json:"five_hour"`
	SevenDay              Window `json:"seven_day"`
	EnforcementMode       string `json:"enforcement_mode"`
	CooldownRelease       string `json:"cooldown_release"`
	MonitorOnly           bool   `json:"monitor_only"`
	PollIntervalMinutes   int    `json:"poll_interval_minutes"`
	ResetBufferMinutes    int    `json:"reset_buffer_minutes"`
	RetryCount            int    `json:"retry_count"`
	MaxConcurrentRequests int    `json:"max_concurrent_requests"`
}

// Balance evens out the 7-day usage: the account that used least comes first.
type Balance struct {
	Enabled bool `json:"enabled"`
	// MinGap is how many points above the lowest account the account in use
	// must be before another one takes its place.
	MinGap int `json:"min_gap"`
}

type Dashboard struct {
	Enabled bool   `json:"enabled"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
}

type Storage struct {
	Database      string `json:"database"`
	RetentionDays int    `json:"retention_days"`
}

type Logging struct {
	Level string `json:"level"`
}

// Default returns a safe configuration: loopback only, standalone, no dashboard.
func Default() Config {
	return Config{
		CLIProxy: CLIProxy{BaseURL: "http://127.0.0.1:8317", RequestTimeoutSeconds: 30},
		Process: Process{
			Mode: ProcessStandalone, Arguments: []string{}, AutoStart: true, AutoRestart: true,
			MaxRestartAttempts: 5, StartupTimeoutSeconds: 60,
		},
		Quota: Quota{
			FiveHour:        Window{Enabled: true, Threshold: 60},
			SevenDay:        Window{Enabled: true, Threshold: 80},
			EnforcementMode: ModeOR, CooldownRelease: ReleaseAllClear,
			PollIntervalMinutes: 3, ResetBufferMinutes: 2, RetryCount: 2, MaxConcurrentRequests: 2,
		},
		Balance:   Balance{MinGap: 2},
		Dashboard: Dashboard{Host: "127.0.0.1", Port: 8318},
		Storage:   Storage{Database: "./data/quota.db", RetentionDays: 90},
		Logging:   Logging{Level: "info"},
	}
}

// ValidThreshold reports whether a usage percentage is an accepted threshold.
func ValidThreshold(v float64) bool { return v >= 1 && v <= 100 }

// ValidMode reports whether an enforcement mode is known.
func ValidMode(m string) bool { return m == ModeOR || m == ModeAND }

// ValidRelease reports whether a cooldown release behaviour is known.
func ValidRelease(r string) bool { return r == ReleaseAllClear || r == ReleasePolicy }

// IsLoopbackHost reports whether host names this machine only.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Validate returns every problem at once so a user can fix them in one pass.
func (c Config) Validate() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	rangeInt := func(name string, v, lo, hi int) {
		if v < lo || v > hi {
			bad("%s must be between %d and %d (got %d)", name, lo, hi, v)
		}
	}

	u, err := url.Parse(c.CLIProxy.BaseURL)
	switch {
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
		bad("cliproxy.base_url must be an http(s) URL")
	case u.User != nil || u.RawQuery != "" || u.Fragment != "":
		bad("cliproxy.base_url must not contain credentials, a query or a fragment")
	case u.Scheme == "http" && !IsLoopbackHost(u.Hostname()):
		bad("cliproxy.base_url must use https for a non-local host, otherwise the management key travels in clear text")
	}
	rangeInt("cliproxy.request_timeout_seconds", c.CLIProxy.RequestTimeoutSeconds, 1, 300)

	if c.Process.Mode != ProcessManaged && c.Process.Mode != ProcessStandalone {
		bad("process.mode must be %q or %q", ProcessManaged, ProcessStandalone)
	}
	if c.Process.Mode == ProcessManaged && c.Process.ExecutablePath == "" {
		bad("process.executable_path is required in managed mode")
	}
	for name, p := range map[string]string{"executable_path": c.Process.ExecutablePath, "working_directory": c.Process.WorkingDirectory} {
		if p != "" && (!filepath.IsAbs(p) || strings.HasPrefix(filepath.ToSlash(p), "//")) {
			bad("process.%s must be a full path on a local drive", name)
		}
	}
	rangeInt("process.startup_timeout_seconds", c.Process.StartupTimeoutSeconds, 1, 600)
	rangeInt("process.max_restart_attempts", c.Process.MaxRestartAttempts, 0, 100)

	for name, w := range map[string]Window{"five_hour": c.Quota.FiveHour, "seven_day": c.Quota.SevenDay} {
		if !ValidThreshold(w.Threshold) {
			bad("quota.%s.threshold must be between 1 and 100 (got %g)", name, w.Threshold)
		}
	}
	if !ValidMode(c.Quota.EnforcementMode) {
		bad("quota.enforcement_mode must be %q or %q", ModeOR, ModeAND)
	}
	if !ValidRelease(c.Quota.CooldownRelease) {
		bad("quota.cooldown_release must be %q or %q", ReleaseAllClear, ReleasePolicy)
	}
	rangeInt("quota.poll_interval_minutes", c.Quota.PollIntervalMinutes, 1, 1440)
	rangeInt("quota.reset_buffer_minutes", c.Quota.ResetBufferMinutes, 0, 120)
	rangeInt("quota.retry_count", c.Quota.RetryCount, 0, 10)
	rangeInt("quota.max_concurrent_requests", c.Quota.MaxConcurrentRequests, 1, 16)

	rangeInt("balance.min_gap", c.Balance.MinGap, 1, 50)

	switch c.Dashboard.Host {
	case "127.0.0.1", "::1", "localhost":
	default:
		bad("dashboard.host must be 127.0.0.1, ::1 or localhost: the dashboard is for this PC only")
	}
	rangeInt("dashboard.port", c.Dashboard.Port, 1, 65535)
	if c.Storage.Database == "" {
		bad("storage.database is required")
	}
	rangeInt("storage.retention_days", c.Storage.RetentionDays, 1, 3650)
	switch c.Logging.Level {
	case "debug", "info", "warn", "error":
	default:
		bad("logging.level must be debug, info, warn or error")
	}
	return errors.Join(errs...)
}

// Manager owns the configuration file and the current validated snapshot.
type Manager struct {
	path string

	mu       sync.RWMutex
	cur      Config
	key      string
	keyErr   error
	modTime  time.Time
	size     int64
	onChange func()
}

// DefaultPath prefers a config.json beside the executable (portable install),
// then the per-user application data folder.
func DefaultPath() string {
	if p := os.Getenv("CPAQM_CONFIG"); p != "" {
		return p
	}
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), "config.json")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return UserPath()
}

// UserPath is the configuration in the per-user application data folder.
func UserPath() string {
	base, err := os.UserConfigDir()
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		base, err = local, nil
	}
	if err != nil {
		return "config.json"
	}
	return filepath.Join(base, "CPAQuotaManager", "config.json")
}

// Open loads path, creating it with safe defaults when it does not exist.
func Open(path string) (*Manager, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	m := &Manager{path: abs}
	if _, err := os.Stat(abs); errors.Is(err, os.ErrNotExist) {
		if err := m.write(Default()); err != nil {
			return nil, fmt.Errorf("create config: %w", err)
		}
	}
	return m, m.load()
}

func (m *Manager) Path() string { return m.path }

// Dir is the folder relative paths in the configuration are resolved against.
func (m *Manager) Dir() string { return filepath.Dir(m.path) }

func (m *Manager) DatabasePath() string {
	p := m.Get().Storage.Database
	if !filepath.IsAbs(p) {
		p = filepath.Join(m.Dir(), p)
	}
	return p
}

// DataDir holds the database, logs and runtime files.
func (m *Manager) DataDir() string { return filepath.Dir(m.DatabasePath()) }

func (m *Manager) Get() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	c := m.cur
	c.Process.Arguments = append([]string{}, m.cur.Process.Arguments...)
	return c
}

// ManagementKey returns the decrypted key. The error explains an unreadable key.
func (m *Manager) ManagementKey() (string, error) {
	if k := os.Getenv(EnvManagementKey); k != "" {
		return k, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.key, m.keyErr
}

// OnChange registers a callback invoked after a new snapshot becomes active.
func (m *Manager) OnChange(f func()) {
	m.mu.Lock()
	m.onChange = f
	m.mu.Unlock()
}

func decode(raw []byte) (Config, error) {
	c := Default()
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("parse config: %w", err)
	}
	if c.Process.Arguments == nil {
		c.Process.Arguments = []string{}
	}
	return c, nil
}

func (m *Manager) load() error {
	raw, err := os.ReadFile(m.path)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	c, err := decode(raw)
	if err != nil {
		return err
	}
	if err := c.Validate(); err != nil {
		return fmt.Errorf("invalid config %s:\n%w", m.path, err)
	}
	if k := c.CLIProxy.ManagementKey; k != "" && !security.IsProtected(k) {
		if c.CLIProxy.ManagementKey, err = security.Protect(k); err != nil {
			return fmt.Errorf("protect management key: %w", err)
		}
		if err := m.write(c); err != nil {
			return fmt.Errorf("store protected management key: %w", err)
		}
	}
	m.activate(c)
	return nil
}

func (m *Manager) activate(c Config) {
	key, keyErr := "", error(nil)
	if c.CLIProxy.ManagementKey != "" {
		if key, keyErr = security.Unprotect(c.CLIProxy.ManagementKey); keyErr != nil {
			keyErr = fmt.Errorf("management key cannot be decrypted by this Windows user; run `config set-key` again: %w", keyErr)
		}
	}
	m.mu.Lock()
	m.cur, m.key, m.keyErr = c, key, keyErr
	if st, err := os.Stat(m.path); err == nil {
		m.modTime, m.size = st.ModTime(), st.Size()
	}
	cb := m.onChange
	m.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// ReloadIfChanged picks up edits made outside this process. On error the
// previous valid snapshot stays active.
func (m *Manager) ReloadIfChanged() (bool, error) {
	st, err := os.Stat(m.path)
	if err != nil {
		return false, err
	}
	m.mu.Lock()
	same := st.ModTime().Equal(m.modTime) && st.Size() == m.size
	// Remember a broken file too, so it is reported once instead of every tick.
	m.modTime, m.size = st.ModTime(), st.Size()
	m.mu.Unlock()
	if same {
		return false, nil
	}
	return true, m.load()
}

// Update applies edit to a copy, validates it, persists it and activates it.
func (m *Manager) Update(edit func(*Config) error) error {
	c := m.Get()
	if err := edit(&c); err != nil {
		return err
	}
	if err := c.Validate(); err != nil {
		return err
	}
	if err := m.write(c); err != nil {
		return err
	}
	m.activate(c)
	return nil
}

// SetManagementKey encrypts and stores a key. An empty key clears it.
func (m *Manager) SetManagementKey(key string) error {
	key = strings.TrimSpace(key)
	protected := ""
	if key != "" {
		var err error
		if protected, err = security.Protect(key); err != nil {
			return err
		}
	}
	return m.Update(func(c *Config) error { c.CLIProxy.ManagementKey = protected; return nil })
}

// SetPath sets one dotted field, e.g. "quota.five_hour.threshold" = "55".
func (m *Manager) SetPath(path, value string) error {
	if path == "cliproxy.management_key" {
		return errors.New("use `config set-key` so the key does not end up in shell history")
	}
	return m.Update(func(c *Config) error {
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		var tree map[string]any
		if err := json.Unmarshal(raw, &tree); err != nil {
			return err
		}
		parts := strings.Split(path, ".")
		node := tree
		for _, p := range parts[:len(parts)-1] {
			next, ok := node[p].(map[string]any)
			if !ok {
				return fmt.Errorf("unknown setting %q", path)
			}
			node = next
		}
		leaf := parts[len(parts)-1]
		old, ok := node[leaf]
		if !ok {
			return fmt.Errorf("unknown setting %q", path)
		}
		if _, isString := old.(string); isString {
			node[leaf] = value
		} else {
			var v any
			if err := json.Unmarshal([]byte(value), &v); err != nil {
				return fmt.Errorf("%s: %q is not a valid value", path, value)
			}
			node[leaf] = v
		}
		if raw, err = json.Marshal(tree); err != nil {
			return err
		}
		next, err := decode(raw)
		if err != nil {
			return fmt.Errorf("%s: %q has the wrong type", path, value)
		}
		*c = next
		return nil
	})
}

// Redacted returns a copy that is safe to print.
func (c Config) Redacted() Config {
	if c.CLIProxy.ManagementKey != "" {
		c.CLIProxy.ManagementKey = "<set, protected by Windows DPAPI>"
	}
	return c
}

func (m *Manager) write(c Config) error {
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(m.path), ".config-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(raw, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), m.path)
}
