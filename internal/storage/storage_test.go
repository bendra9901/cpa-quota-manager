package storage

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func open(t *testing.T, path string) *DB {
	t.Helper()
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func num(v float64) *float64 { return &v }

func TestStateSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "quota.db")
	d := open(t, path)
	now := time.Now().Truncate(time.Millisecond)
	a := Account{ID: "a", Name: "a", Present: true, State: Cooldown5Hour, Owner: OwnerManager, RemoteDisabled: true,
		FiveUtil: num(61), CooldownStartedAt: now, CooldownFiveReset: now.Add(time.Hour)}
	if err := d.SaveAccount(t.Context(), a, Transition{AccountID: "a", At: now, From: Active, To: Cooldown5Hour}); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveOverrides(t.Context(), "a", Overrides{FiveThreshold: num(50)}); err != nil {
		t.Fatal(err)
	}
	d.Close()

	got, err := open(t, path).Account(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != Cooldown5Hour || got.Owner != OwnerManager || !got.CooldownFiveReset.Equal(a.CooldownFiveReset) ||
		*got.FiveUtil != 61 || got.SevenUtil != nil || *got.Overrides.FiveThreshold != 50 {
		t.Fatalf("state changed across a restart: %+v", got)
	}
}

func TestUnknownAccount(t *testing.T) {
	if _, err := open(t, filepath.Join(t.TempDir(), "q.db")).Account(t.Context(), "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestSnapshotPeaksCountAndPrune(t *testing.T) {
	d := open(t, filepath.Join(t.TempDir(), "q.db"))
	from := time.Now().Add(-10 * time.Hour).Truncate(time.Millisecond)
	var in []Snapshot
	for i := range 600 { // one reading a minute
		v := float64(i % 60)
		in = append(in, Snapshot{AccountID: "a", At: from.Add(time.Duration(i) * time.Minute), FiveUtil: &v, State: Active})
	}
	in = append(in, Snapshot{AccountID: "b", At: from.Add(90 * time.Minute), SevenUtil: num(12), State: Active},
		Snapshot{AccountID: "a", At: from.Add(-time.Minute), FiveUtil: num(99), State: Active})
	if err := d.AddSnapshots(t.Context(), in); err != nil {
		t.Fatal(err)
	}

	peaks, err := d.SnapshotPeaks(t.Context(), Filter{AccountID: "a", From: from}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(peaks) != 10 {
		t.Fatalf("%d steps, want 10", len(peaks))
	}
	for i, p := range peaks {
		if want := from.Add(time.Duration(i)*time.Hour + 30*time.Minute); *p.FiveUtil != 59 || p.SevenUtil != nil || !p.At.Equal(want) {
			t.Errorf("step %d: %v at %v, want 59 at %v", i, *p.FiveUtil, p.At, want)
		}
	}
	if n, err := d.CountSnapshots(t.Context(), Filter{From: from, Limit: 5}); err != nil || n != 601 {
		t.Errorf("count %d, %v; want 601", n, err)
	}

	if _, err := d.Prune(t.Context(), from.Add(5*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n, _ := d.CountSnapshots(t.Context(), Filter{}); n != 300 {
		t.Errorf("%d readings left after pruning, want 300", n)
	}
}

func TestUsageAddsUpAndIsNeverPruned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	d := open(t, path)
	hour := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	row := Usage{Hour: hour, AccountID: "a", Model: "m", Requests: 1, Input: 1, CacheWrite5m: 2, CacheWrite1h: 3, CacheRead: 4, Output: 5}
	later, fast, other := row, row, row
	later.Hour, fast.Tier, other.AccountID = hour.Add(time.Hour), "fast", "b"
	for _, batch := range [][]Usage{{row, later}, {row, fast, other}, nil} {
		if err := d.AddUsage(t.Context(), batch); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Prune(t.Context(), hour.AddDate(1, 0, 0)); err != nil {
		t.Fatal(err)
	}
	d.Close()
	d = open(t, path)

	got, err := d.Usage(t.Context(), Filter{})
	if err != nil {
		t.Fatal(err)
	}
	three := Usage{Hour: hour, AccountID: "a", Model: "m", Requests: 3, Input: 3, CacheWrite5m: 6, CacheWrite1h: 9, CacheRead: 12, Output: 15}
	if want := []Usage{three, fast, other}; !slices.Equal(got, want) {
		t.Errorf("all time:\n got %+v\nwant %+v", got, want)
	}
	// The hour in which the period starts counts in full.
	got, err = d.Usage(t.Context(), Filter{AccountID: "a", From: hour.Add(90 * time.Minute)})
	if err != nil || !slices.Equal(got, []Usage{later}) {
		t.Errorf("period: %+v %v", got, err)
	}
	if got, err = d.Usage(t.Context(), Filter{To: hour}); err != nil || len(got) != 0 {
		t.Errorf("before the first record: %+v %v", got, err)
	}
	if n := three.Tokens(); n != 45 {
		t.Errorf("%d tokens, want 45", n)
	}
}
