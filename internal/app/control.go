package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"cpa-quota-manager/internal/config"
	"cpa-quota-manager/internal/security"
	"cpa-quota-manager/internal/storage"
)

// The control channel lets CLI commands talk to the running engine. It listens
// on a random loopback port and requires a per-run token. The token is stored
// DPAPI-encrypted, so only the same Windows user can use it.

// ErrNotRunning means no engine is active for this configuration.
var ErrNotRunning = errors.New("Quota Manager is not running")

type runtimeInfo struct {
	PID   int    `json:"pid"`
	Addr  string `json:"addr"`
	Token string `json:"token"`
}

func runtimePath(cfg *config.Manager) string { return filepath.Join(cfg.DataDir(), "runtime.json") }

// Lock guarantees a single engine per data folder. The returned function
// releases it. ok is false when another instance holds it.
func Lock(cfg *config.Manager) (release func(), ok bool, err error) {
	sum := sha256.Sum256([]byte(strings.ToLower(cfg.DataDir())))
	name, err := windows.UTF16PtrFromString(`Global\CPAQuotaManager-` + hex.EncodeToString(sum[:12]))
	if err != nil {
		return nil, false, err
	}
	h, err := windows.CreateMutex(nil, false, name)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		if h != 0 {
			windows.CloseHandle(h)
		}
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return func() { windows.CloseHandle(h) }, true, nil
}

type control struct {
	srv  *http.Server
	path string
	// unclean means that the previous run never removed its runtime file.
	unclean bool
}

func (c *control) close() {
	os.Remove(c.path)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if c.srv.Shutdown(ctx) != nil {
		c.srv.Close()
	}
}

type actionRequest struct {
	ID        string             `json:"id"`
	Action    string             `json:"action"`
	Overrides *storage.Overrides `json:"overrides,omitempty"`
}

func (a *App) startControl() (*control, error) {
	_, statErr := os.Stat(runtimePath(a.Cfg))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	token := security.NewToken()
	sealed, err := security.Protect(token)
	if err != nil {
		ln.Close()
		return nil, err
	}

	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any, err error) {
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			v = map[string]string{"error": err.Error()}
		}
		_ = json.NewEncoder(w).Encode(v)
	}
	ok := map[string]bool{"ok": true}
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		s, err := a.Status(r.Context())
		reply(w, s, err)
	})
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) {
		if a.embedded {
			reply(w, nil, errors.New("Quota Manager runs inside CLIProxyAPI as a plugin and stops with it; to switch it off, set plugins.configs.cpa-quota-manager.enabled to false in CLIProxyAPI's config.yaml"))
			return
		}
		reply(w, ok, nil)
		go a.Stop()
	})
	mux.HandleFunc("POST /poll", func(w http.ResponseWriter, r *http.Request) {
		a.Poll()
		reply(w, ok, nil)
	})
	mux.HandleFunc("POST /reload", func(w http.ResponseWriter, r *http.Request) {
		_, err := a.Cfg.ReloadIfChanged()
		reply(w, ok, err)
	})
	mux.HandleFunc("POST /account", func(w http.ResponseWriter, r *http.Request) {
		var in actionRequest
		err := json.NewDecoder(r.Body).Decode(&in)
		if err == nil {
			if in.Overrides != nil {
				err = a.SetOverrides(r.Context(), in.ID, *in.Overrides)
			} else {
				err = a.AccountAction(r.Context(), in.ID, in.Action)
			}
		}
		reply(w, ok, err)
	})
	mux.HandleFunc("POST /dashboard/start", func(w http.ResponseWriter, r *http.Request) {
		url, err := a.DashboardLink()
		reply(w, map[string]string{"url": url}, err)
	})
	mux.HandleFunc("POST /dashboard/stop", func(w http.ResponseWriter, r *http.Request) {
		a.StopDashboard()
		reply(w, ok, nil)
	})

	want := []byte("Bearer " + token)
	guarded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		mux.ServeHTTP(w, r)
	})
	c := &control{path: runtimePath(a.Cfg), unclean: statErr == nil, srv: &http.Server{Handler: guarded, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute}}
	raw, _ := json.Marshal(runtimeInfo{PID: os.Getpid(), Addr: ln.Addr().String(), Token: sealed})
	if err := os.WriteFile(c.path, raw, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	go c.srv.Serve(ln)
	return c, nil
}

// Remote is a client for the control channel of the running engine.
type Remote struct {
	info  runtimeInfo
	token string
}

// Connect returns ErrNotRunning when no engine answers.
func Connect(cfg *config.Manager) (*Remote, error) {
	raw, err := os.ReadFile(runtimePath(cfg))
	if err != nil {
		return nil, ErrNotRunning
	}
	r := &Remote{}
	if json.Unmarshal(raw, &r.info) != nil {
		return nil, ErrNotRunning
	}
	host, _, err := net.SplitHostPort(r.info.Addr)
	if err != nil || !config.IsLoopbackHost(host) {
		return nil, ErrNotRunning
	}
	if r.token, err = security.Unprotect(r.info.Token); err != nil {
		return nil, fmt.Errorf("the running instance belongs to another Windows user: %w", err)
	}
	if _, err := r.Status(); err != nil {
		return nil, ErrNotRunning // stale file after a crash
	}
	return r, nil
}

func (r *Remote) call(method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, "http://"+r.info.Addr+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	client := http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return errors.New(e.Error)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (r *Remote) PID() int { return r.info.PID }

func (r *Remote) Status() (Status, error) {
	var s Status
	err := r.call(http.MethodGet, "/status", nil, &s)
	return s, err
}

func (r *Remote) Stop() error   { return r.call(http.MethodPost, "/stop", nil, nil) }
func (r *Remote) Poll() error   { return r.call(http.MethodPost, "/poll", nil, nil) }
func (r *Remote) Reload() error { return r.call(http.MethodPost, "/reload", nil, nil) }

func (r *Remote) AccountAction(id, action string) error {
	return r.call(http.MethodPost, "/account", actionRequest{ID: id, Action: action}, nil)
}

func (r *Remote) SetOverrides(id string, o storage.Overrides) error {
	return r.call(http.MethodPost, "/account", actionRequest{ID: id, Overrides: &o}, nil)
}

func (r *Remote) StartDashboard() (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	err := r.call(http.MethodPost, "/dashboard/start", nil, &out)
	return out.URL, err
}

func (r *Remote) StopDashboard() error {
	return r.call(http.MethodPost, "/dashboard/stop", nil, nil)
}
