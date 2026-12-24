package cliproxy_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"cpa-quota-manager/internal/cliproxy"
	"cpa-quota-manager/tests/mock"
)

func client(url, secret string, timeout time.Duration) *cliproxy.Client {
	return cliproxy.New(func() cliproxy.Settings {
		return cliproxy.Settings{BaseURL: url, Key: secret, Timeout: timeout}
	})
}

func accounts() []*mock.Account {
	return []*mock.Account{
		{ID: "claude-a.json", Index: "1", Five: 12, Seven: 34},
		{ID: "claude-key", Index: "2", Type: "api_key"},
		{ID: "codex-b.json", Index: "3", Provider: "codex"},
	}
}

func TestBothApiGenerations(t *testing.T) {
	for _, d := range []string{"v8", "v0"} {
		t.Run(d, func(t *testing.T) {
			srv := mock.New("s", accounts()...)
			srv.Dialect = d
			ts := httptest.NewServer(srv)
			defer ts.Close()
			c := client(ts.URL, "s", time.Second)
			creds, err := c.Credentials(t.Context())
			if err != nil || len(creds) != 3 {
				t.Fatal(creds, err)
			}
			if api, ver := c.Info(); api != d || ver != "8.1.36-mock" {
				t.Fatal(api, ver)
			}
			if !creds[0].IsClaudeOAuth() || creds[1].IsClaudeOAuth() || creds[2].IsClaudeOAuth() {
				t.Fatal("only Claude OAuth accounts have a quota")
			}
			if u, err := c.ClaudeUsage(t.Context(), "1"); err != nil || u.StatusCode != 200 {
				t.Fatal(u, err)
			}
			if err := c.SetDisabled(t.Context(), creds[0], true); err != nil {
				t.Fatal(err)
			}
			if creds, _ = c.Credentials(t.Context()); !creds[0].Disabled {
				t.Fatal("status change had no effect")
			}
			if creds[0].Priority != 0 {
				t.Fatal("no priority must read as 0")
			}
			if err := c.SetPriority(t.Context(), creds[0], 7); err != nil {
				t.Fatal(err)
			}
			if creds, _ = c.Credentials(t.Context()); creds[0].Priority != 7 || !creds[0].Disabled {
				t.Fatalf("priority change: %+v", creds[0])
			}
		})
	}
}

func TestRejectedKeyIsNotRetried(t *testing.T) {
	srv := mock.New("right")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c := client(ts.URL, "wrong", time.Second)
	for range 20 {
		if _, err := c.Credentials(t.Context()); !errors.Is(err, cliproxy.ErrKeyRejected) {
			t.Fatal(err)
		}
	}
	if srv.AuthFails != 1 {
		t.Fatalf("%d attempts would get this address banned", srv.AuthFails)
	}
	c.AllowRetry()
	_, _ = c.Credentials(t.Context())
	if srv.AuthFails != 2 {
		t.Fatal("an explicit retry must reach the server")
	}
}

func TestMissingKeySendsNothing(t *testing.T) {
	srv := mock.New("right")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	if _, err := client(ts.URL, "", time.Second).Credentials(t.Context()); !errors.Is(err, cliproxy.ErrNoKey) || srv.AuthFails != 0 {
		t.Fatal(err)
	}
}

func TestErrors(t *testing.T) {
	body, status := "", 200
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked = true }))
	defer other.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status == 302 {
			w.Header().Set("Location", other.URL)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()
	c := client(ts.URL, "s", time.Second)
	for _, x := range []struct {
		status int
		body   string
	}{{200, "<html>"}, {200, "{}"}, {200, `{"files":null}`}, {500, `{"error":"boom"}`}, {302, ""}} {
		status, body = x.status, x.body
		if _, err := c.Credentials(t.Context()); err == nil {
			t.Errorf("%+v was accepted", x)
		}
	}
	if leaked {
		t.Fatal("a redirect must not be followed with the key")
	}
	status = 404
	if _, err := c.Credentials(t.Context()); !errors.Is(err, cliproxy.ErrNoManagement) {
		t.Fatal(err)
	}
}

func TestTimeoutAndConnectionFailure(t *testing.T) {
	srv := mock.New("s", accounts()...)
	srv.Delay = 500 * time.Millisecond
	ts := httptest.NewServer(srv)
	c := client(ts.URL, "s", 100*time.Millisecond)
	if _, err := c.ClaudeUsage(t.Context(), "1"); err == nil || cliproxy.NotApplied(err) {
		t.Fatalf("a timeout is ambiguous: %v", err)
	}
	ts.Close()
	if err := c.Reachable(t.Context()); err == nil {
		t.Fatal("closed server is reachable")
	}
	if _, err := c.Credentials(t.Context()); err == nil {
		t.Fatal("expected an error")
	}
	if _, err := c.ClaudeUsage(t.Context(), ""); err == nil {
		t.Fatal("a request without auth_index would be sent unauthenticated")
	}
}
