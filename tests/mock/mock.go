// Package mock imitates the parts of CLIProxyAPI's Management API that Quota
// Manager uses, following the v8.1.36 source. It never contacts Anthropic.
package mock

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

type Account struct {
	ID, Index, Email, Provider, Type string
	Disabled, SignIn                 bool
	UpdatedAt                        time.Time
	Priority                         int

	// Usage response. Body wins over the numbers when set.
	Five, Seven           float64
	FiveReset, SevenReset time.Time
	Status                int
	Body                  string
	RetryAfter            string
}

type Server struct {
	Secret string
	// Dialect is "v8" (default) or "v0".
	Dialect string

	mu       sync.Mutex
	accounts []*Account
	fails    int
	banned   bool

	Patches    []string // "id=disabled"
	Priorities []string // "id=priority"
	UsageCalls int
	AuthFails  int
	InFlight   int
	MaxFlight  int
	Delay      time.Duration
	// Before runs before a PATCH is applied; DropPatch applies it and then
	// breaks the connection, FailPatch answers 500 without applying it.
	Before    func(*Account)
	DropPatch bool
	FailPatch bool
	// FailPriority answers a priority change with 500 without applying it.
	FailPriority bool
}

func New(secret string, accounts ...*Account) *Server {
	s := &Server{Secret: secret, Dialect: "v8"}
	for _, a := range accounts {
		if a.Provider == "" {
			a.Provider = "claude"
		}
		if a.Type == "" {
			a.Type = "oauth"
		}
		s.accounts = append(s.accounts, a)
	}
	return s
}

// Add lists more accounts from now on. Their provider and type must be set.
func (s *Server) Add(accounts ...*Account) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accounts = append(s.accounts, accounts...)
}

// Edit runs f with the server locked.
func (s *Server) Edit(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(code int, msg string) { reply(code, map[string]string{"error": msg}) }
	if r.URL.Path == "/" {
		reply(200, map[string]string{"message": "CLI Proxy API Server"})
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/"+s.Dialect+"/management")
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("X-CPA-VERSION", "8.1.36-mock")
	s.mu.Lock()
	if s.banned {
		s.mu.Unlock()
		fail(403, "IP banned due to too many failed attempts. Try again in 30m0s")
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+s.Secret {
		s.AuthFails++
		if s.fails++; s.fails >= 5 {
			s.banned = true
		}
		s.mu.Unlock()
		fail(401, "invalid management key")
		return
	}
	s.fails = 0
	s.mu.Unlock()

	if s.Dialect == "v0" {
		path = map[string]string{"/auth-files": "/credentials", "/auth-files/status": "/credentials/status", "/auth-files/fields": "/credentials/fields", "/api-call": "/requests/api-call"}[path]
	}
	switch r.Method + " " + path {
	case "GET /credentials":
		reply(200, map[string]any{"observed_at": time.Now(), "files": s.list()})
	case "PATCH /credentials/status":
		s.patch(r, reply, fail)
	case "PATCH /credentials/fields":
		s.fields(r, reply, fail)
	case "POST /requests/api-call":
		s.usage(r, reply, fail)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) list() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	files := []map[string]any{}
	for _, a := range s.accounts {
		f := map[string]any{
			"id": a.ID, "auth_index": a.Index, "name": a.ID, "type": a.Provider, "provider": a.Provider, "email": a.Email,
			"account_type": a.Type, "disabled": a.Disabled, "status": "active", "requires_sign_in": a.SignIn,
			"organization_type": "claude_team", "cooldowns": nil, "recent_requests": []int{},
		}
		if !a.UpdatedAt.IsZero() {
			f["updated_at"] = a.UpdatedAt
		}
		if a.Priority != 0 {
			f["priority"] = a.Priority
		}
		files = append(files, f)
	}
	return files
}

func (s *Server) patch(r *http.Request, reply func(int, any), fail func(int, string)) {
	var in struct {
		Name      string `json:"name"`
		AuthIndex string `json:"auth_index"`
		Disabled  *bool  `json:"disabled"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.Name == "" || in.Disabled == nil {
		fail(400, "invalid request body")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.accounts {
		if a.ID != in.Name || (in.AuthIndex != "" && a.Index != in.AuthIndex) {
			continue
		}
		if s.Before != nil {
			s.Before(a)
		}
		if s.FailPatch {
			fail(500, "failed to update auth")
			return
		}
		a.Disabled, a.UpdatedAt = *in.Disabled, time.Now()
		s.Patches = append(s.Patches, fmt.Sprintf("%s=%v", a.ID, a.Disabled))
		if s.DropPatch {
			panic(http.ErrAbortHandler)
		}
		reply(200, map[string]any{"status": "ok", "disabled": a.Disabled})
		return
	}
	fail(404, "auth file not found")
}

// fields stores every key it gets in the credential file, as CLIProxyAPI does,
// so anything but name and priority is a mistake.
func (s *Server) fields(r *http.Request, reply func(int, any), fail func(int, string)) {
	var in struct {
		Name     string `json:"name"`
		Priority *int   `json:"priority"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil || in.Name == "" || in.Priority == nil {
		fail(400, "invalid request body")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.FailPriority {
		fail(500, "failed to update auth")
		return
	}
	for _, a := range s.accounts {
		if a.ID == in.Name {
			a.Priority, a.UpdatedAt = *in.Priority, time.Now()
			s.Priorities = append(s.Priorities, fmt.Sprintf("%s=%d", a.ID, a.Priority))
			reply(200, map[string]any{"status": "ok"})
			return
		}
	}
	fail(404, "auth file not found")
}

func (s *Server) usage(r *http.Request, reply func(int, any), fail func(int, string)) {
	var in struct {
		AuthIndex string            `json:"auth_index"`
		Method    string            `json:"method"`
		URL       string            `json:"url"`
		Header    map[string]string `json:"header"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		fail(400, "invalid body")
		return
	}
	if in.Method != "GET" || in.URL != "https://api.anthropic.com/api/oauth/usage" || in.Header["Authorization"] != "Bearer $TOKEN$" || in.Header["anthropic-beta"] != "oauth-2025-04-20" {
		fail(400, "mock: unexpected upstream request")
		return
	}
	s.mu.Lock()
	s.UsageCalls++
	s.InFlight++
	s.MaxFlight = max(s.MaxFlight, s.InFlight)
	delay := s.Delay
	var acc *Account
	for _, a := range s.accounts {
		if a.Index == in.AuthIndex {
			c := *a
			acc = &c
		}
	}
	s.mu.Unlock()
	time.Sleep(delay)
	s.mu.Lock()
	s.InFlight--
	s.mu.Unlock()
	if acc == nil {
		fail(400, "auth credential not found for auth_index")
		return
	}
	status, body, header := acc.Status, acc.Body, map[string][]string{}
	if status == 0 {
		status = 200
	}
	if acc.RetryAfter != "" {
		header["Retry-After"] = []string{acc.RetryAfter}
	}
	if body == "" {
		win := func(v float64, reset time.Time) map[string]any {
			m := map[string]any{"utilization": v, "resets_at": nil}
			if !reset.IsZero() {
				m["resets_at"] = reset.Format("2006-01-02T15:04:05.000000-07:00")
			}
			return m
		}
		raw, _ := json.Marshal(map[string]any{"five_hour": win(acc.Five, acc.FiveReset), "seven_day": win(acc.Seven, acc.SevenReset), "seven_day_opus": nil, "extra_usage": map[string]any{"is_enabled": false}})
		body = string(raw)
	}
	reply(200, map[string]any{"status_code": status, "header": header, "body": body})
}
