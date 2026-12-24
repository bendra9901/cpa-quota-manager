// Package scheduler runs the polling loop on a single goroutine and timer.
package scheduler

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"cpa-quota-manager/internal/rotation"
)

const (
	firstRetry = 5 * time.Second
	// minGap keeps a cooldown wake-up from causing back-to-back cycles.
	minGap = 15 * time.Second
	// configCheck is how often configuration edits are looked for.
	configCheck = 10 * time.Second
)

// Status is a point-in-time view of the loop.
type Status struct {
	Connected     bool      `json:"connected"`
	LastAttemptAt time.Time `json:"last_attempt_at,omitzero"`
	LastSyncAt    time.Time `json:"last_sync_at,omitzero"`
	NextAt        time.Time `json:"next_check_at,omitzero"`
	LastError     string    `json:"last_error,omitempty"`
}

type Scheduler struct {
	Cycle    func(context.Context) (rotation.Result, error)
	Interval func() time.Duration
	// Reload checks for configuration edits; it runs between cycles.
	Reload func()
	// Connection is called only when the connection state flips.
	Connection func(ctx context.Context, connected bool, err error)
	Log        *slog.Logger

	wake chan struct{}
	mu   sync.Mutex
	st   Status
}

func New(cycle func(context.Context) (rotation.Result, error), interval func() time.Duration, log *slog.Logger) *Scheduler {
	return &Scheduler{Cycle: cycle, Interval: interval, Log: log, wake: make(chan struct{}, 1)}
}

// Wake requests a cycle as soon as possible. It never blocks.
func (s *Scheduler) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Scheduler) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

// Run polls until ctx is cancelled.
func (s *Scheduler) Run(ctx context.Context) {
	known := false
	failures := 0
	reload := time.NewTicker(configCheck)
	defer reload.Stop()
	for ctx.Err() == nil {
		start := time.Now()
		res, err := s.Cycle(ctx)
		if ctx.Err() != nil {
			return
		}
		// Accounts were listed, so the connection works even if one account failed.
		connected := err == nil || res.Accounts > 0
		wait := s.Interval()
		if connected {
			failures = 0
			if !res.Wake.IsZero() {
				wait = min(wait, max(time.Until(res.Wake), minGap))
			}
		} else {
			wait = min(wait, firstRetry<<min(failures, 6))
			failures++
		}

		s.mu.Lock()
		flipped := !known || s.st.Connected != connected
		known = true
		s.st.Connected, s.st.LastAttemptAt, s.st.NextAt, s.st.LastError = connected, start, time.Now().Add(wait), ""
		if err != nil {
			s.st.LastError = err.Error()
		}
		if connected {
			s.st.LastSyncAt = start
		}
		s.mu.Unlock()
		if flipped && s.Connection != nil {
			s.Connection(ctx, connected, err)
		}
		if err != nil {
			s.Log.Warn("monitoring cycle reported a problem", "error", err, "retry_in", wait.Round(time.Second))
		} else {
			s.Log.Info("quota retrieved", "accounts", res.Accounts, "checked", res.Checked, "failed", res.Failed, "took", time.Since(start).Round(time.Millisecond))
		}

		timer := time.NewTimer(wait)
	waiting:
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-s.wake:
				timer.Stop()
				break waiting
			case <-timer.C:
				break waiting
			case <-reload.C:
				if s.Reload != nil {
					s.Reload()
				}
			}
		}
	}
}
