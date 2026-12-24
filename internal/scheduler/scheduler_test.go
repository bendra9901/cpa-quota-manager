package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"cpa-quota-manager/internal/rotation"
)

// run drives the loop on a fake clock and returns when each cycle started.
func run(t *testing.T, length time.Duration, cycle func(n int) (rotation.Result, error), during func(*Scheduler)) (starts []time.Duration, flips []bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), length)
		defer cancel()
		s := New(func(context.Context) (rotation.Result, error) {
			starts = append(starts, time.Since(begin))
			return cycle(len(starts))
		}, func() time.Duration { return 3 * time.Minute }, slog.New(slog.DiscardHandler))
		s.Connection = func(_ context.Context, ok bool, _ error) { flips = append(flips, ok) }
		if during != nil {
			go during(s)
		}
		s.Run(ctx)
	})
	return
}

func same(t *testing.T, got []time.Duration, want ...time.Duration) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("cycles at %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("cycles at %v, want %v", got, want)
		}
	}
}

var ok = rotation.Result{Accounts: 1}

func TestInterval(t *testing.T) {
	starts, flips := run(t, 7*time.Minute, func(int) (rotation.Result, error) { return ok, nil }, nil)
	same(t, starts, 0, 3*time.Minute, 6*time.Minute)
	if len(flips) != 1 || !flips[0] {
		t.Fatalf("connection events %v, want one", flips)
	}
}

func TestBackoffAndRecovery(t *testing.T) {
	down := errors.New("down")
	starts, flips := run(t, 4*time.Minute, func(n int) (rotation.Result, error) {
		if n <= 4 {
			return rotation.Result{}, down
		}
		return ok, nil
	}, nil)
	same(t, starts, 0, 5*time.Second, 15*time.Second, 35*time.Second, 75*time.Second)
	if len(flips) != 2 || flips[0] || !flips[1] {
		t.Fatalf("connection events %v, want down then up", flips)
	}
}

func TestOneFailedAccountIsNotAnOutage(t *testing.T) {
	starts, flips := run(t, 4*time.Minute, func(int) (rotation.Result, error) { return ok, errors.New("one account failed") }, nil)
	same(t, starts, 0, 3*time.Minute)
	if len(flips) != 1 || !flips[0] {
		t.Fatalf("connection events %v", flips)
	}
}

func TestWakesForCooldownResetAndOnRequest(t *testing.T) {
	starts, _ := run(t, 3*time.Minute, func(n int) (rotation.Result, error) {
		r := ok
		if n == 1 {
			r.Wake = time.Now().Add(time.Minute)
		}
		return r, nil
	}, func(s *Scheduler) {
		time.Sleep(90 * time.Second)
		s.Wake()
	})
	same(t, starts, 0, time.Minute, 90*time.Second)
}

// Saving settings several times in a row once made Anthropic answer with 429.
func TestBurstsShareOneCycle(t *testing.T) {
	good := func(int) (rotation.Result, error) { return ok, nil }
	starts, _ := run(t, 2*time.Minute, good, func(s *Scheduler) {
		time.Sleep(10 * time.Second)
		for range 6 {
			s.Changed()
			time.Sleep(time.Second)
		}
		time.Sleep(44 * time.Second) // 60 s: far from the cycle at 30 s
		s.Changed()
	})
	same(t, starts, 0, 30*time.Second, time.Minute)

	starts, _ = run(t, time.Minute, good, func(s *Scheduler) {
		time.Sleep(time.Second)
		s.Wake()
		s.Changed()
		time.Sleep(time.Second)
		s.Wake()
	})
	same(t, starts, 0, 5*time.Second)
}

func TestChangesApplyAtOnceWhileDisconnected(t *testing.T) {
	starts, _ := run(t, 7*time.Second, func(n int) (rotation.Result, error) {
		if n < 2 {
			return rotation.Result{}, errors.New("key rejected")
		}
		return ok, nil
	}, func(s *Scheduler) {
		time.Sleep(time.Second)
		s.Changed()
	})
	same(t, starts, 0, time.Second)
}
