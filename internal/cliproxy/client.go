// Package cliproxy is the only place that knows CLIProxyAPI's Management API.
//
// The contract was verified against the CLIProxyAPI v8.1.36 source
// (see docs/INTEGRATION.md). Differences between API generations are isolated
// in the dialect table, so the rest of the program sees one interface.
package cliproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Credential is the non-secret metadata CLIProxyAPI exposes for one account.
type Credential struct {
	ID             string    `json:"id"`
	AuthIndex      string    `json:"auth_index"`
	Name           string    `json:"name"`
	Provider       string    `json:"provider"`
	Type           string    `json:"type"`
	Email          string    `json:"email"`
	AccountType    string    `json:"account_type"`
	Status         string    `json:"status"`
	StatusMessage  string    `json:"status_message"`
	Disabled       bool      `json:"disabled"`
	Priority       int       `json:"priority"` // higher is used first; 0 when not set
	RequiresSignIn bool      `json:"requires_sign_in"`
	UpdatedAt      time.Time `json:"updated_at"`
	OrgType        string    `json:"organization_type"`
	RateLimitTier  string    `json:"rate_limit_tier"`
}

// IsClaudeOAuth selects Claude accounts that have a subscription quota.
func (c Credential) IsClaudeOAuth() bool {
	p := c.Provider
	if p == "" {
		p = c.Type
	}
	return strings.EqualFold(p, "claude") && c.AccountType != "api_key" && c.ID != "" && c.AuthIndex != ""
}

// UpstreamResponse is the provider's answer relayed by the api-call endpoint.
type UpstreamResponse struct {
	StatusCode int                 `json:"status_code"`
	Header     map[string][]string `json:"header"`
	Body       string              `json:"body"`
}

// API is what the engine needs from CLIProxyAPI.
type API interface {
	Credentials(ctx context.Context) ([]Credential, error)
	SetDisabled(ctx context.Context, c Credential, disabled bool) error
	SetPriority(ctx context.Context, c Credential, priority int) error
	ClaudeUsage(ctx context.Context, authIndex string) (UpstreamResponse, error)
}

var (
	ErrNoKey = errors.New("no management key configured; run `cpa-quota-manager config set-key`")
	// ErrKeyRejected is sticky: CLIProxyAPI bans an address for 30 minutes after
	// 5 failed attempts, so a rejected key is never retried automatically.
	ErrKeyRejected  = errors.New("CLIProxyAPI rejected the management key")
	ErrNoManagement = errors.New("CLIProxyAPI does not expose a supported Management API (is management.secret-key set?)")
)

// HTTPError is a non-2xx answer from CLIProxyAPI itself.
type HTTPError struct {
	Op      string
	Status  int
	Message string
}

func (e *HTTPError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("%s: HTTP %d", e.Op, e.Status)
	}
	return fmt.Sprintf("%s: HTTP %d: %s", e.Op, e.Status, e.Message)
}

// NotApplied reports whether err proves that a write had no effect. Timeouts,
// dropped connections and 5xx answers are ambiguous and return false.
func NotApplied(err error) bool {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Status >= 400 && he.Status < 500
	}
	return errors.Is(err, ErrNoKey) || errors.Is(err, ErrKeyRejected) || errors.Is(err, ErrNoManagement)
}

// dialect describes one generation of the Management API.
type dialect struct {
	name                             string
	list, status, fields, apiRequest string
}

// Newest first. Both share request and response bodies in the verified source.
var dialects = []dialect{
	{"v8", "/v8/management/credentials", "/v8/management/credentials/status", "/v8/management/credentials/fields", "/v8/management/requests/api-call"},
	{"v0", "/v0/management/auth-files", "/v0/management/auth-files/status", "/v0/management/auth-files/fields", "/v0/management/api-call"},
}

const (
	usageURL   = "https://api.anthropic.com/api/oauth/usage"
	oauthBeta  = "oauth-2025-04-20"
	userAgent  = "cpa-quota-manager/1.0"
	maxBody    = 16 << 20
	keyLockout = 31 * time.Minute
)

// Settings are read on every request so configuration changes apply live.
type Settings struct {
	BaseURL string
	Key     string
	KeyErr  error
	Timeout time.Duration
}

type Client struct {
	settings func() Settings
	http     *http.Client
	now      func() time.Time

	mu          sync.Mutex
	base        string
	dialect     *dialect
	version     string
	rejectedKey string
	rejectedAt  time.Time
}

func New(settings func() Settings) *Client {
	return &Client{
		settings: settings,
		now:      time.Now,
		http: &http.Client{
			// No proxy: the management key must only ever reach base_url.
			Transport: &http.Transport{
				MaxIdleConns: 4, MaxIdleConnsPerHost: 4, IdleConnTimeout: 5 * time.Minute,
				TLSHandshakeTimeout: 10 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Info reports the negotiated API generation and CLIProxyAPI version.
func (c *Client) Info() (api, version string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dialect != nil {
		api = c.dialect.name
	}
	return api, c.version
}

// AllowRetry forgets a rejected key. Call it only on an explicit user action.
func (c *Client) AllowRetry() {
	c.mu.Lock()
	c.rejectedKey = ""
	c.mu.Unlock()
}

// Reachable is an unauthenticated liveness probe; it cannot trip the key ban.
func (c *Client) Reachable(ctx context.Context) error {
	s := c.settings()
	ctx, cancel := context.WithTimeout(ctx, min(s.Timeout, 5*time.Second))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.BaseURL, "/")+"/", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 500 {
		return &HTTPError{Op: "health check", Status: resp.StatusCode}
	}
	return nil
}

func (c *Client) do(ctx context.Context, op, method, path string, in, out any) error {
	s := c.settings()
	if s.KeyErr != nil {
		return s.KeyErr
	}
	if s.Key == "" {
		return ErrNoKey
	}
	c.mu.Lock()
	locked := s.Key == c.rejectedKey && c.now().Sub(c.rejectedAt) < keyLockout
	c.mu.Unlock()
	if locked {
		return ErrKeyRejected
	}

	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(s.BaseURL, "/")+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.Key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return fmt.Errorf("%s: read response: %w", op, err)
	}
	if len(raw) > maxBody {
		return fmt.Errorf("%s: response is too large", op)
	}

	c.mu.Lock()
	if v := resp.Header.Get("X-CPA-VERSION"); v != "" {
		c.version = v
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		c.rejectedKey, c.rejectedAt = s.Key, c.now()
	} else {
		c.rejectedKey = ""
	}
	c.mu.Unlock()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		he := &HTTPError{Op: op, Status: resp.StatusCode, Message: errorMessage(raw)}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return fmt.Errorf("%w (%w)", ErrKeyRejected, he)
		}
		return he
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("%s: unexpected response format: %w", op, err)
		}
	}
	return nil
}

func errorMessage(raw []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(raw, &e)
	if len(e.Error) > 200 {
		e.Error = e.Error[:200]
	}
	return e.Error
}

// Credentials lists all credentials and negotiates the API generation.
func (c *Client) Credentials(ctx context.Context) ([]Credential, error) {
	base := c.settings().BaseURL
	c.mu.Lock()
	if c.base != base {
		c.base, c.dialect, c.version = base, nil, ""
	}
	try := dialects
	if c.dialect != nil {
		try = []dialect{*c.dialect}
	}
	c.mu.Unlock()

	for _, d := range try {
		var out struct {
			Files *[]Credential `json:"files"`
		}
		err := c.do(ctx, "list credentials", http.MethodGet, d.list, nil, &out)
		var he *HTTPError
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		if out.Files == nil {
			return nil, errors.New("list credentials: response has no \"files\" list")
		}
		c.mu.Lock()
		if c.base == base {
			c.dialect = &d
		}
		c.mu.Unlock()
		return *out.Files, nil
	}
	c.mu.Lock()
	c.dialect = nil // CLIProxyAPI may have been replaced; negotiate again next time
	c.mu.Unlock()
	return nil, ErrNoManagement
}

func (c *Client) current(ctx context.Context) (dialect, error) {
	c.mu.Lock()
	d := c.dialect
	c.mu.Unlock()
	if d != nil {
		return *d, nil
	}
	if _, err := c.Credentials(ctx); err != nil {
		return dialect{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dialect == nil {
		return dialect{}, ErrNoManagement
	}
	return *c.dialect, nil
}

// SetDisabled changes only the credential's availability flag.
func (c *Client) SetDisabled(ctx context.Context, cred Credential, disabled bool) error {
	d, err := c.current(ctx)
	if err != nil {
		return err
	}
	in := map[string]any{"name": cred.Name, "auth_index": cred.AuthIndex, "disabled": disabled}
	var out struct {
		Status   string `json:"status"`
		Disabled *bool  `json:"disabled"`
	}
	if err := c.do(ctx, "set credential status", http.MethodPatch, d.status, in, &out); err != nil {
		return err
	}
	if out.Disabled != nil && *out.Disabled != disabled {
		return errors.New("set credential status: CLIProxyAPI reported a different state than requested")
	}
	return nil
}

// SetPriority changes only the credential's place in the order of use.
func (c *Client) SetPriority(ctx context.Context, cred Credential, priority int) error {
	d, err := c.current(ctx)
	if err != nil {
		return err
	}
	// CLIProxyAPI stores every key of this request in the credential file, so
	// it must not contain anything else, not even auth_index.
	in := map[string]any{"name": cred.Name, "priority": priority}
	return c.do(ctx, "set credential priority", http.MethodPatch, d.fields, in, nil)
}

// ClaudeUsage asks CLIProxyAPI to call Anthropic's usage endpoint as the given
// account. $TOKEN$ is substituted by CLIProxyAPI, so no token is ever seen here.
func (c *Client) ClaudeUsage(ctx context.Context, authIndex string) (UpstreamResponse, error) {
	var out UpstreamResponse
	if authIndex == "" {
		// Without an index CLIProxyAPI would send the request unauthenticated.
		return out, errors.New("claude usage: account has no auth_index")
	}
	d, err := c.current(ctx)
	if err != nil {
		return out, err
	}
	in := map[string]any{
		"auth_index": authIndex, "method": http.MethodGet, "url": usageURL,
		"header": map[string]string{
			"Authorization":  "Bearer $TOKEN$",
			"Accept":         "application/json",
			"Content-Type":   "application/json",
			"anthropic-beta": oauthBeta,
			"User-Agent":     userAgent,
		},
	}
	err = c.do(ctx, "claude usage", http.MethodPost, d.apiRequest, in, &out)
	return out, err
}

// RetryAfter parses the provider's Retry-After header, if any.
func (r UpstreamResponse) RetryAfter(now time.Time) time.Duration {
	for k, v := range r.Header {
		if !strings.EqualFold(k, "Retry-After") || len(v) == 0 {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimSpace(v[0])); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
		if t, err := http.ParseTime(v[0]); err == nil && t.After(now) {
			return t.Sub(now)
		}
	}
	return 0
}
