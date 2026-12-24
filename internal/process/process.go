// Package process optionally starts, watches and stops CLIProxyAPI. It only
// ever terminates the exact process instance it started itself.
package process

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"cpa-quota-manager/internal/config"
	"cpa-quota-manager/internal/security"
)

const (
	healthEvery  = 30 * time.Second
	attemptReset = 10 * time.Minute // a stable run this long clears the attempt count
	maxBackoff   = time.Minute
	stopGrace    = 15 * time.Second
)

// Status is shown by the CLI and the dashboard.
type Status struct {
	Mode     string `json:"mode"`
	State    string `json:"state"`
	PID      uint32 `json:"pid,omitempty"`
	Owned    bool   `json:"started_by_quota_manager"`
	Restarts int    `json:"restarts"`
	Error    string `json:"error,omitempty"`
}

// Manager supervises CLIProxyAPI according to the live configuration.
type Manager struct {
	Config func() config.Process
	// Probe is an unauthenticated reachability check of CLIProxyAPI.
	Probe func(context.Context) error
	// Load and Store persist ownership across Quota Manager restarts.
	Load  func() string
	Store func(string)
	// Ready is called whenever a process we started becomes reachable.
	Ready func()
	Event func(level slog.Level, kind, msg string)
	// Output receives the child's redacted stdout/stderr.
	Output io.Writer
	// Backoff is the first restart delay.
	Backoff time.Duration

	mu    sync.Mutex
	owned Identity
	st    Status
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.st
	st.Mode, st.PID, st.Owned = m.Config().Mode, m.owned.PID, m.owned.PID != 0
	return st
}

func (m *Manager) set(state string, err error) {
	m.mu.Lock()
	m.st.State, m.st.Error = state, ""
	if err != nil {
		m.st.Error = err.Error()
	}
	m.mu.Unlock()
}

func (m *Manager) setOwned(id Identity) {
	raw := ""
	if id.PID != 0 {
		b, _ := json.Marshal(id)
		raw = string(b)
	}
	m.mu.Lock()
	m.owned = id
	m.mu.Unlock()
	m.Store(raw)
}

func (m *Manager) current() Identity {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.owned
}

// Run supervises until ctx is cancelled. Call Shutdown afterwards.
func (m *Manager) Run(ctx context.Context) {
	// Reclaim a process started by a previous run, if it is the same instance.
	var prev Identity
	if raw := m.Load(); raw != "" && json.Unmarshal([]byte(raw), &prev) == nil && prev.Alive() {
		m.setOwned(prev)
	} else if raw != "" {
		m.setOwned(Identity{})
	}

	attempts, first := 0, true
	var lastStart time.Time
	for ctx.Err() == nil {
		cfg := m.Config()
		managed := cfg.Mode == config.ProcessManaged
		reachable := m.Probe(ctx) == nil
		owned := m.current()
		ours := owned.Alive()
		if owned.PID != 0 && !ours {
			m.setOwned(Identity{})
			m.Event(slog.LevelWarn, "process.exited", fmt.Sprintf("CLIProxyAPI process %d exited", owned.PID))
		}
		if reachable && !lastStart.IsZero() && time.Since(lastStart) > attemptReset {
			attempts = 0
		}

		// Start only at launch, or to replace a process we had started. An
		// external instance that was stopped on purpose is left alone.
		replace := owned.PID != 0 && !ours
		wait := healthEvery
		switch {
		case reachable:
			m.set("running", nil)
		case !managed:
			m.set("unreachable", nil)
		case ours:
			m.set("starting or not responding", nil)
		case (first && cfg.AutoStart) || ((replace || attempts > 0) && cfg.AutoRestart):
			if attempts > cfg.MaxRestartAttempts {
				m.set("failed", errors.New("restart limit reached; start CLIProxyAPI manually or restart Quota Manager"))
				if replace || attempts == cfg.MaxRestartAttempts+1 {
					m.Event(slog.LevelError, "process.gave_up", "CLIProxyAPI restart limit reached, giving up")
					attempts++
				}
				break
			}
			if attempts > 0 && !sleep(ctx, min(m.Backoff<<min(attempts-1, 10), maxBackoff)) {
				return
			}
			attempts++
			lastStart = time.Now()
			if err := m.start(ctx, cfg, attempts > 1); err != nil && ctx.Err() == nil {
				m.set("failed", err)
				m.Event(slog.LevelError, "process.start_failed", "cannot start CLIProxyAPI: "+err.Error())
				wait = 0
			}
		default:
			m.set("not running", nil)
		}
		first = false
		if !m.waitOrExit(ctx, wait) {
			return
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// waitOrExit sleeps for d, returning early when the owned process exits.
func (m *Manager) waitOrExit(ctx context.Context, d time.Duration) bool {
	id := m.current()
	if id.PID == 0 || d == 0 {
		return sleep(ctx, d)
	}
	h, err := id.openVerified(0)
	if err != nil {
		return ctx.Err() == nil
	}
	defer windows.CloseHandle(h)
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false
		}
		if waitHandle(h, 500*time.Millisecond) {
			return true
		}
	}
	return ctx.Err() == nil
}

func (m *Manager) start(ctx context.Context, cfg config.Process, restart bool) error {
	path, err := filepath.Abs(cfg.ExecutablePath)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(time.Duration(cfg.StartupTimeoutSeconds) * time.Second)
	// Someone may be starting it right now: wait for that instance instead of
	// launching a duplicate that would fight over the port.
	if id, ok := findByPath(path); ok {
		m.set("waiting for an instance started elsewhere", nil)
		for id.Alive() && time.Now().Before(deadline) {
			if m.Probe(ctx) == nil {
				m.set("running", nil)
				m.Ready()
				return nil
			}
			if !sleep(ctx, 500*time.Millisecond) {
				return ctx.Err()
			}
		}
		if id.Alive() {
			return fmt.Errorf("process %d is already running from that path but does not answer on the configured base_url", id.PID)
		}
	}

	cmd := exec.Command(path, cfg.Arguments...)
	cmd.Dir = cfg.WorkingDirectory
	if cmd.Dir == "" {
		cmd.Dir = filepath.Dir(path)
	}
	hidden(cmd)
	out, w := io.Pipe()
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		w.Close()
		return err
	}
	go m.capture(out)
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		w.Close()
		exited <- err
	}()
	id, err := identify(uint32(cmd.Process.Pid))
	if err != nil {
		select {
		case werr := <-exited:
			return fmt.Errorf("process exited immediately: %v", werr)
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
			return fmt.Errorf("cannot identify the started process: %w", err)
		}
	}
	m.setOwned(id)
	verb := "started"
	if restart {
		verb = "restarted"
		m.mu.Lock()
		m.st.Restarts++
		m.mu.Unlock()
	}
	m.set("starting", nil)
	m.Event(slog.LevelInfo, "process."+verb, fmt.Sprintf("CLIProxyAPI %s (process %d)", verb, id.PID))

	for {
		if m.Probe(ctx) == nil {
			m.set("running", nil)
			m.Ready()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case werr := <-exited:
			m.setOwned(Identity{})
			return fmt.Errorf("process exited during startup: %v", werr)
		case <-time.After(300 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			// Keep it: it may just be slow, and it is still tracked as ours.
			m.Event(slog.LevelWarn, "process.slow_start", "CLIProxyAPI is running but not reachable within the startup timeout")
			return nil
		}
	}
}

// capture copies child output line by line, redacted and length-limited.
func (m *Manager) capture(r *io.PipeReader) {
	br := bufio.NewReaderSize(r, 8<<10)
	for {
		line, isPrefix, err := br.ReadLine()
		if err != nil {
			return
		}
		text := security.Redact(string(line))
		for isPrefix && err == nil {
			_, isPrefix, err = br.ReadLine() // drop the rest of an oversized line
		}
		_, _ = io.WriteString(m.Output, text+"\n")
	}
}

// Shutdown stops CLIProxyAPI only if this program started it and the
// configuration asks for it. Externally started instances are never touched.
func (m *Manager) Shutdown() {
	id := m.current()
	if id.PID == 0 || !m.Config().StopManagedProcessOnExit {
		return
	}
	h, err := id.openVerified(windows.PROCESS_TERMINATE)
	if err != nil {
		m.setOwned(Identity{})
		return
	}
	defer windows.CloseHandle(h)
	if err := requestBreak(id.PID); err != nil || !waitHandle(h, stopGrace) {
		m.Event(slog.LevelWarn, "process.terminated", "CLIProxyAPI did not stop gracefully and was terminated")
		if err := windows.TerminateProcess(h, 1); err != nil {
			m.Event(slog.LevelError, "process.stop_failed", "cannot stop CLIProxyAPI: "+err.Error())
			return
		}
		waitHandle(h, 5*time.Second)
	} else {
		m.Event(slog.LevelInfo, "process.stopped", "CLIProxyAPI stopped")
	}
	m.setOwned(Identity{})
}
