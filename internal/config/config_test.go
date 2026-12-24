package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func open(t *testing.T) *Manager {
	t.Helper()
	m, err := Open(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestDefaultsAreValidAndSafe(t *testing.T) {
	c := open(t).Get()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.Quota.FiveHour != (Window{true, 60}) || c.Quota.SevenDay != (Window{true, 80}) || c.Dashboard.Enabled || c.Quota.PollIntervalMinutes != 3 || c.Quota.ResetBufferMinutes != 2 || c.Balance != (Balance{false, 2}) {
		t.Fatalf("%+v", c)
	}
}

func TestValidation(t *testing.T) {
	for name, edit := range map[string]func(*Config){
		"threshold 0":        func(c *Config) { c.Quota.FiveHour.Threshold = 0 },
		"threshold 101":      func(c *Config) { c.Quota.SevenDay.Threshold = 101 },
		"mode":               func(c *Config) { c.Quota.EnforcementMode = "xor" },
		"interval":           func(c *Config) { c.Quota.PollIntervalMinutes = 0 },
		"concurrency":        func(c *Config) { c.Quota.MaxConcurrentRequests = 0 },
		"public dashboard":   func(c *Config) { c.Dashboard.Host = "0.0.0.0" },
		"clear text remote":  func(c *Config) { c.CLIProxy.BaseURL = "http://example.com:8317" },
		"url with login":     func(c *Config) { c.CLIProxy.BaseURL = "http://a:b@127.0.0.1" },
		"managed needs path": func(c *Config) { c.Process.Mode = ProcessManaged },
		"gap 0":              func(c *Config) { c.Balance.MinGap = 0 },
		"gap 51":             func(c *Config) { c.Balance.MinGap = 51 },
		"log level":          func(c *Config) { c.Logging.Level = "loud" },
	} {
		c := Default()
		edit(&c)
		if c.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestPlaintextValueIsProtectedOnLoad(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	const plain = "plain-management-value"
	// A byte order mark is what Windows editors may add.
	if err := os.WriteFile(p, []byte("\ufeff"+`{"cliproxy":{"management_key":"`+plain+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p)
	if strings.Contains(string(raw), plain) || !strings.Contains(string(raw), "dpapi:") {
		t.Fatal("the value is still readable in the file")
	}
	if got, err := m.ManagementKey(); got != plain || err != nil {
		t.Fatalf("%q %v", got, err)
	}
	if strings.Contains(m.Get().Redacted().CLIProxy.ManagementKey, "dpapi:") {
		t.Fatal("redacted output leaks the blob")
	}
}

func TestSetPath(t *testing.T) {
	m := open(t)
	if err := m.SetPath("quota.five_hour.threshold", "55"); err != nil || m.Get().Quota.FiveHour.Threshold != 55 {
		t.Fatal(err)
	}
	if err := m.SetPath("process.arguments", `["-config","C:\\a b\\c.yaml"]`); err != nil || len(m.Get().Process.Arguments) != 2 {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"quota.five_hour.threshold": "200", "quota.nope": "1", "quota.five_hour.enabled": "maybe", "cliproxy.management_key": "x", "nope": "1"} {
		if m.SetPath(k, v) == nil {
			t.Errorf("%s=%s was accepted", k, v)
		}
	}
	again, err := Open(m.Path())
	if err != nil || again.Get().Quota.FiveHour.Threshold != 55 {
		t.Fatalf("not persisted: %v", err)
	}
}

func TestLiveReloadKeepsLastValidConfig(t *testing.T) {
	m := open(t)
	changes := 0
	m.OnChange(func() { changes++ })
	write := func(s string) {
		if err := os.WriteFile(m.Path(), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(m.Path(), time.Now(), time.Now().Add(time.Duration(len(s))*time.Second))
	}
	write(`{"quota":{"five_hour":{"enabled":true,"threshold":45}}}`)
	if ok, err := m.ReloadIfChanged(); !ok || err != nil || m.Get().Quota.FiveHour.Threshold != 45 || changes != 1 {
		t.Fatalf("%v %v %d", ok, err, changes)
	}
	write(`{"quota":{"five_hour":{"threshold":4500}}}`)
	if _, err := m.ReloadIfChanged(); err == nil || m.Get().Quota.FiveHour.Threshold != 45 {
		t.Fatal("a broken file must not replace the active settings")
	}
	if ok, err := m.ReloadIfChanged(); ok || err != nil {
		t.Fatal("the same broken file must be reported once")
	}
}

func TestProcessPathsMustBeLocalAndAbsolute(t *testing.T) {
	for path, ok := range map[string]bool{`C:\CPA\cli-proxy-api.exe`: true, `cli-proxy-api.exe`: false, `\\server\share\x.exe`: false, `//server/share/x.exe`: false, `\x.exe`: false} {
		c := Default()
		c.Process.Mode, c.Process.ExecutablePath = ProcessManaged, path
		if err := c.Validate(); (err == nil) != ok {
			t.Errorf("%s: %v", path, err)
		}
	}
}

func TestBalanceSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"quota":{"poll_interval_minutes":5}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Get().Balance; got != (Balance{false, 2}) {
		t.Fatalf("a file from an older version gives %+v", got)
	}
	for k, v := range map[string]string{"balance.enabled": "true", "balance.min_gap": "3"} {
		if err := m.SetPath(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if m, err = Open(path); err != nil || m.Get().Balance != (Balance{true, 3}) {
		t.Fatal(m.Get().Balance, err)
	}
}
