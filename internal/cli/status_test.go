package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cpa-quota-manager/internal/config"
	"cpa-quota-manager/internal/storage"
)

func TestStatusShowsTokensAndCost(t *testing.T) {
	cfg, err := config.Open(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	status := func() string {
		t.Helper()
		var out bytes.Buffer
		if err := (&cmd{out: &out, errOut: &out}).run([]string{"--config", cfg.Path(), "status"}); err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(out.String()) {
			if rest, ok := strings.CutPrefix(line, "Tokens "); ok {
				return strings.TrimSpace(rest)
			}
		}
		t.Fatalf("no tokens in the status:\n%s", out.String())
		return ""
	}
	if got := status(); got != "none counted yet" {
		t.Errorf("empty: %q", got)
	}

	db, err := storage.Open(cfg.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	first := time.Date(2026, 12, 28, 5, 0, 0, 0, time.Local)
	if err := db.AddUsage(t.Context(), []storage.Usage{{Hour: first, AccountID: "a", Model: "claude-opus-5-6", Requests: 1, Input: 1_500_000}}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if got, want := status(), "1.50M since 2026-12-28, worth $6.00 at API prices"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	if db, err = storage.Open(cfg.DatabasePath()); err != nil {
		t.Fatal(err)
	}
	if err := db.AddUsage(t.Context(), []storage.Usage{{Hour: first, AccountID: "a", Model: "claude-next-9", Requests: 1, Input: 500_000}}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if got, want := status(), "2.00M since 2026-12-28, worth $6.00 at API prices (500.0K tokens of models without a known price are not in it)"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
