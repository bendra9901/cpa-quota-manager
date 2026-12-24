package process

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"cpa-quota-manager/internal/config"
)

// The test binary doubles as a fake CLIProxyAPI and as the break helper.
func TestMain(m *testing.M) {
	switch {
	case len(os.Args) == 3 && os.Args[1] == BreakHelper:
		if err := SendBreak(os.Args[2]); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	case len(os.Args) >= 3 && os.Args[1] == "fake-proxy":
		mode := ""
		if len(os.Args) > 3 {
			mode = os.Args[3]
		}
		fakeProxy(os.Args[2], mode)
	}
	os.Exit(m.Run())
}

// fakeProxy exits at once when mode is "crash"; any other mode is a file that
// proves a graceful shutdown.
func fakeProxy(addr, mode string) {
	fmt.Println("fake proxy up Authorization: Bearer abcdef123456789")
	if mode == "crash" {
		os.Exit(3)
	}
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
	go func() {
		<-ch
		if mode != "" {
			_ = os.WriteFile(mode, []byte("ok"), 0o600)
		}
		os.Exit(0)
	}()
	go func() { time.Sleep(time.Minute); os.Exit(9) }() // never outlive the tests
	_ = http.ListenAndServe(addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	os.Exit(4)
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type world struct {
	t      *testing.T
	m      *Manager
	addr   string
	out    *syncBuf
	events *syncBuf
	mu     sync.Mutex
	stored string
	cfg    config.Process
	stop   func()
}

func setup(t *testing.T, args ...string) *world {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	// A separate copy: a process running from the same path as the configured
	// executable (such as this test binary) counts as an existing instance.
	self, _ := os.Executable()
	raw, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "fake-proxy.exe")
	if err := os.WriteFile(exe, raw, 0o700); err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, addr: addr, out: &syncBuf{}, events: &syncBuf{}}
	w.cfg = config.Default().Process
	w.cfg.Mode, w.cfg.ExecutablePath, w.cfg.StartupTimeoutSeconds = config.ProcessManaged, exe, 10
	w.cfg.Arguments = append([]string{"fake-proxy", addr}, args...)
	return w
}

func (w *world) store() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stored
}

func (w *world) probe(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+w.addr, nil)
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// run starts a manager; stop ends the loop and performs the exit policy.
func (w *world) run() {
	w.m = &Manager{
		Config: func() config.Process { return w.cfg }, Probe: w.probe, Load: w.store,
		Store: func(s string) { w.mu.Lock(); w.stored = s; w.mu.Unlock() },
		Ready: func() {}, Output: w.out, Backoff: 50 * time.Millisecond,
		Event: func(_ slog.Level, kind, msg string) { fmt.Fprintln(w.events, kind, msg) },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.m.Run(ctx); close(done) }()
	var once sync.Once
	w.stop = func() { once.Do(func() { cancel(); <-done; w.m.Shutdown() }) }
	w.t.Cleanup(w.stop)
}

func (w *world) eventually(what string, f func() bool) {
	w.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
		if f() {
			return
		}
	}
	w.t.Fatalf("timeout: %s\nstatus %+v\nevents %s", what, w.m.Status(), w.events)
}

func (w *world) running() bool { return w.m.Status().State == "running" }

func kill(t *testing.T, pid uint32) {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if err := windows.TerminateProcess(h, 7); err != nil {
		t.Fatal(err)
	}
}

func TestManagedStartRestartAndGracefulStop(t *testing.T) {
	t.Parallel()
	flag := filepath.Join(t.TempDir(), "graceful")
	w := setup(t, flag)
	w.cfg.StopManagedProcessOnExit = true
	w.run()
	w.eventually("start", w.running)
	first := w.m.Status()
	if !first.Owned || first.PID == 0 {
		t.Fatalf("%+v", first)
	}
	kill(t, first.PID)
	w.eventually("restart", func() bool { s := w.m.Status(); return w.running() && s.PID != first.PID && s.PID != 0 })
	if s := w.m.Status(); s.Restarts != 1 {
		t.Fatalf("%+v", s)
	}
	if o := w.out.String(); !strings.Contains(o, "fake proxy up") || strings.Contains(o, "abcdef123456789") {
		t.Fatalf("output must be captured and redacted: %s", o)
	}
	w.stop()
	if _, err := os.Stat(flag); err != nil {
		t.Fatalf("the process was not asked to stop gracefully: %s", w.events)
	}
	if w.probe(t.Context()) == nil || w.store() != "" {
		t.Fatal("process should be gone")
	}
}

func TestProcessSurvivesAndIsReclaimed(t *testing.T) {
	t.Parallel()
	w := setup(t)
	w.run()
	w.eventually("start", w.running)
	pid := w.m.Status().PID
	w.stop() // stop_managed_process_on_exit is false
	if w.probe(t.Context()) != nil {
		t.Fatal("the process must keep running")
	}
	w.cfg.StopManagedProcessOnExit = true
	w.run()
	w.eventually("reclaim", func() bool { s := w.m.Status(); return w.running() && s.Owned && s.PID == pid })
	w.stop()
	if w.probe(t.Context()) == nil {
		t.Fatal("a reclaimed process must be stoppable")
	}
}

func TestExternalProcessIsNeverTouched(t *testing.T) {
	for _, mode := range []string{config.ProcessManaged, config.ProcessStandalone} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			w := setup(t)
			w.cfg.Mode, w.cfg.StopManagedProcessOnExit = mode, true
			ext := exec.Command(w.cfg.ExecutablePath, "fake-proxy", w.addr)
			if err := ext.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ext.Process.Kill(); _ = ext.Wait() }()
			for w.probe(t.Context()) != nil {
				time.Sleep(20 * time.Millisecond)
			}
			w.run()
			w.eventually("detect", w.running)
			if w.m.Status().Owned {
				t.Fatal("external process must not be owned")
			}
			w.stop()
			if err := w.probe(t.Context()); err != nil {
				t.Fatal("external process was stopped")
			}
		})
	}
}

func TestStandaloneNeverStartsAnything(t *testing.T) {
	t.Parallel()
	w := setup(t)
	w.cfg.Mode = config.ProcessStandalone
	w.run()
	w.eventually("unreachable", func() bool { return w.m.Status().State == "unreachable" })
	if w.probe(t.Context()) == nil || w.events.String() != "" {
		t.Fatal(w.events)
	}
}

func TestRestartLimit(t *testing.T) {
	t.Parallel()
	w := setup(t, "crash")
	w.cfg.MaxRestartAttempts = 2
	w.run()
	w.eventually("give up", func() bool { return strings.Contains(w.events.String(), "process.gave_up") })
	time.Sleep(300 * time.Millisecond)
	if n := strings.Count(w.events.String(), "process.start_failed"); n != 3 {
		t.Fatalf("%d starts, want the first plus 2 restarts:\n%s", n, w.events)
	}
}

func TestIdentityRejectsRecycledPID(t *testing.T) {
	self, err := identify(uint32(os.Getpid()))
	if err != nil || !self.Alive() {
		t.Fatal(err)
	}
	other := self
	other.Created++
	if other.Alive() {
		t.Fatal("a different creation time is a different process")
	}
	if _, err := other.openVerified(windows.PROCESS_TERMINATE); err == nil {
		t.Fatal("must refuse to open an unverified process")
	}
	if errors.Is(SendBreak("0"), nil) || SendBreak("abc") == nil {
		t.Fatal("invalid ids must be refused")
	}
}

func TestNoDuplicateWhenInstanceDoesNotAnswer(t *testing.T) {
	t.Parallel()
	w := setup(t)
	// Same executable, but listening somewhere else.
	other := setup(t)
	ext := exec.Command(w.cfg.ExecutablePath, "fake-proxy", other.addr)
	if err := ext.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ext.Process.Kill(); _ = ext.Wait() }()
	w.cfg.StartupTimeoutSeconds, w.cfg.MaxRestartAttempts = 1, 0
	w.run()
	w.eventually("refusal", func() bool { return strings.Contains(w.events.String(), "already running from that path") })
	w.stop()
	if strings.Contains(w.events.String(), "process.started") {
		t.Fatal("a duplicate was started")
	}
}
