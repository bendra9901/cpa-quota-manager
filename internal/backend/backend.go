// Package backend decides how an account leaves CLIProxyAPI's rotation.
//
// The standalone program disables the account through the Management API. The
// plugin lives inside CLIProxyAPI and leaves the account alone: it only keeps a
// list of accounts that CLIProxyAPI must skip when it picks one for a request.
// The rotation engine sees the same interface and the same semantics.
package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"cpa-quota-manager/internal/cliproxy"
	"cpa-quota-manager/internal/storage"
)

// metaSkipped stores the skipped accounts and since when, so that a restart of
// CLIProxyAPI does not put an account over its limit back into rotation.
const metaSkipped = "plugin_skipped"

type Backend struct {
	cliproxy.API // the Management API
	DB           *storage.DB
	// Observe reports that no automatic change may be made.
	Observe func() bool

	mu       sync.Mutex
	embedded bool
	publish  func(ids []string)
	skipped  map[string]time.Time
	disabled map[string]bool // what CLIProxyAPI itself reported last
}

// New restores the skipped accounts of the last plugin run.
func New(ctx context.Context, api cliproxy.API, db *storage.DB, observe func() bool) (*Backend, error) {
	b := &Backend{API: api, DB: db, Observe: observe, skipped: map[string]time.Time{}, disabled: map[string]bool{}}
	raw, err := db.Meta(ctx, metaSkipped)
	if err != nil || raw == "" {
		return b, err
	}
	if err := json.Unmarshal([]byte(raw), &b.skipped); err != nil {
		return nil, fmt.Errorf("read the list of skipped accounts: %w", err)
	}
	return b, nil
}

// Embed switches to plugin behaviour. publish receives the complete list now
// and after every change.
func (b *Backend) Embed(publish func(ids []string)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.embedded, b.publish = true, publish
	publish(b.ids())
}

func (b *Backend) ids() []string {
	out := make([]string, 0, len(b.skipped))
	for id := range b.skipped {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// Credentials reports a skipped account as disabled, because for the engine it
// is: no request reaches it.
func (b *Backend) Credentials(ctx context.Context) ([]cliproxy.Credential, error) {
	list, err := b.API.Credentials(ctx)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range list {
		c := &list[i]
		b.disabled[c.ID] = c.Disabled
		since, skipped := b.skipped[c.ID]
		if !skipped {
			continue
		}
		if !b.embedded && !b.Observe() {
			// The plugin no longer runs, so nothing skips this account any more.
			// Disable it for real before the engine looks at it.
			if !c.Disabled {
				if err := b.API.SetDisabled(ctx, *c, true); err != nil {
					return nil, fmt.Errorf("take over %s from the plugin: %w", c.Name, err)
				}
				b.disabled[c.ID] = true
			}
			if err := b.set(ctx, c.ID, false); err != nil {
				return nil, err
			}
		}
		if !c.Disabled {
			c.Disabled, c.UpdatedAt = true, since
		}
	}
	return list, nil
}

// SetDisabled takes an account out of rotation or puts it back.
func (b *Backend) SetDisabled(ctx context.Context, c cliproxy.Credential, disabled bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if disabled {
		if b.embedded {
			return b.set(ctx, c.ID, true)
		}
		return b.API.SetDisabled(ctx, c, true)
	}
	// An account the standalone program disabled earlier is really disabled.
	if b.disabled[c.ID] {
		if err := b.API.SetDisabled(ctx, c, false); err != nil {
			return err
		}
		b.disabled[c.ID] = false
	}
	return b.set(ctx, c.ID, false)
}

// set changes the list on disk first and in effect afterwards.
func (b *Backend) set(ctx context.Context, id string, skip bool) error {
	old, was := b.skipped[id]
	if was == skip {
		return nil
	}
	if skip {
		b.skipped[id] = time.Now()
	} else {
		delete(b.skipped, id)
	}
	raw, err := json.Marshal(b.skipped)
	if err == nil {
		err = b.DB.SetMeta(ctx, metaSkipped, string(raw))
	}
	if err != nil {
		delete(b.skipped, id)
		if was {
			b.skipped[id] = old
		}
		return fmt.Errorf("store the list of skipped accounts: %w", err)
	}
	if b.publish != nil {
		b.publish(b.ids())
	}
	return nil
}
