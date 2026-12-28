// Package storage persists account state, quota history and audit data in SQLite.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"cpa-quota-manager/migrations"
)

// ErrNotFound is returned when an account does not exist.
var ErrNotFound = errors.New("account not found")

type DB struct{ sql *sql.DB }

// Open opens (creating if needed) the database and applies pending migrations.
func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	q := url.Values{"_pragma": {
		"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(NORMAL)", "temp_store(MEMORY)", "cache_size(-1024)",
	}, "_txlock": {"immediate"}}
	dsn := (&url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(path), RawQuery: q.Encode()}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection serialises writers in this process and keeps memory low.
	db.SetMaxOpenConns(1)
	d := &DB{sql: db}
	if err := d.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open database %s: %w", path, err)
	}
	return d, nil
}

func (d *DB) Close() error { return d.sql.Close() }

func (d *DB) migrate() error {
	files, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		return err
	}
	sort.Strings(files)
	return d.tx(context.Background(), func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version > len(files) {
			return fmt.Errorf("database schema %d is newer than this program supports (%d)", version, len(files))
		}
		for i := version; i < len(files); i++ {
			script, err := migrations.FS.ReadFile(files[i])
			if err != nil {
				return err
			}
			if _, err := tx.Exec(string(script)); err != nil {
				return fmt.Errorf("migration %s: %w", files[i], err)
			}
			if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (d *DB) tx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func at(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v).UTC()
}

const accountCols = `id,name,auth_index,email,plan,present,remote_disabled,requires_sign_in,
state,prev_state,reason,owner,pending_op,pending_at,pending_state,override,override_until,
cooldown_started_at,cooldown_five_reset,cooldown_seven_reset,
five_util,five_reset,seven_util,seven_reset,last_check_at,last_success_at,last_error,failures`

const settingCols = `set_monitor,set_five_threshold,set_seven_threshold,set_mode,set_release`

func scanAccount(row interface{ Scan(...any) error }) (Account, error) {
	var a Account
	var pend, over, cs, c5, c7, r5, r7, chk, ok int64
	o := &a.Overrides
	err := row.Scan(&a.ID, &a.Name, &a.AuthIndex, &a.Email, &a.Plan, &a.Present, &a.RemoteDisabled, &a.RequiresSignIn,
		&a.State, &a.PrevState, &a.Reason, &a.Owner, &a.PendingOp, &pend, &a.PendingState, &a.Override, &over,
		&cs, &c5, &c7,
		&a.FiveUtil, &r5, &a.SevenUtil, &r7, &chk, &ok, &a.LastError, &a.Failures,
		&o.Monitor, &o.FiveThreshold, &o.SevenThreshold, &o.Mode, &o.Release)
	a.PendingAt, a.OverrideUntil, a.CooldownStartedAt = at(pend), at(over), at(cs)
	a.CooldownFiveReset, a.CooldownSevenReset = at(c5), at(c7)
	a.FiveReset, a.SevenReset, a.LastCheckAt, a.LastSuccessAt = at(r5), at(r7), at(chk), at(ok)
	return a, err
}

// Accounts returns every known account, present ones first.
func (d *DB) Accounts(ctx context.Context) ([]Account, error) {
	rows, err := d.sql.QueryContext(ctx, "SELECT "+accountCols+","+settingCols+" FROM accounts ORDER BY present DESC, name COLLATE NOCASE")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Account{}
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (d *DB) Account(ctx context.Context, id string) (Account, error) {
	a, err := scanAccount(d.sql.QueryRowContext(ctx, "SELECT "+accountCols+","+settingCols+" FROM accounts WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return a, err
}

// SaveAccount upserts state. It deliberately leaves the per-account settings
// alone, because another process (the CLI) may be editing them.
// Transitions are committed in the same transaction as the state they describe.
func (d *DB) SaveAccount(ctx context.Context, a Account, transitions ...Transition) error {
	return d.tx(ctx, func(tx *sql.Tx) error {
		cols := strings.Split(strings.ReplaceAll(accountCols, "\n", ""), ",")
		sets := make([]string, 0, len(cols)-1)
		for _, c := range cols[1:] {
			sets = append(sets, c+"=excluded."+c)
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO accounts("+accountCols+") VALUES(?"+strings.Repeat(",?", len(cols)-1)+
			") ON CONFLICT(id) DO UPDATE SET "+strings.Join(sets, ","),
			a.ID, a.Name, a.AuthIndex, a.Email, a.Plan, a.Present, a.RemoteDisabled, a.RequiresSignIn,
			a.State, a.PrevState, a.Reason, a.Owner, a.PendingOp, ms(a.PendingAt), a.PendingState, a.Override, ms(a.OverrideUntil),
			ms(a.CooldownStartedAt), ms(a.CooldownFiveReset), ms(a.CooldownSevenReset),
			a.FiveUtil, ms(a.FiveReset), a.SevenUtil, ms(a.SevenReset), ms(a.LastCheckAt), ms(a.LastSuccessAt), a.LastError, a.Failures)
		if err != nil {
			return err
		}
		for _, t := range transitions {
			if _, err := tx.ExecContext(ctx, "INSERT INTO transitions(account_id,at,from_state,to_state,reason,actor) VALUES(?,?,?,?,?,?)",
				t.AccountID, ms(t.At), t.From, t.To, t.Reason, t.Actor); err != nil {
				return err
			}
			if err := trackCooldown(ctx, tx, a, t); err != nil {
				return err
			}
		}
		return nil
	})
}

// trackCooldown keeps one row per cooldown period, widening it when a second
// window joins and closing it when the account leaves cooldown.
func trackCooldown(ctx context.Context, tx *sql.Tx, a Account, t Transition) error {
	var err error
	switch {
	case t.To.Cooldown() && t.From.Cooldown():
		_, err = tx.ExecContext(ctx, "UPDATE cooldowns SET kind=?,five_reset=?,seven_reset=? WHERE account_id=? AND ended_at=0",
			t.To, ms(a.CooldownFiveReset), ms(a.CooldownSevenReset), a.ID)
	case t.To.Cooldown():
		_, err = tx.ExecContext(ctx, "INSERT INTO cooldowns(account_id,kind,started_at,five_reset,seven_reset) VALUES(?,?,?,?,?)",
			a.ID, t.To, ms(t.At), ms(a.CooldownFiveReset), ms(a.CooldownSevenReset))
	case t.From.Cooldown():
		_, err = tx.ExecContext(ctx, "UPDATE cooldowns SET ended_at=?,end_reason=? WHERE account_id=? AND ended_at=0", ms(t.At), t.Reason, a.ID)
	}
	return err
}

// SaveOverrides replaces the per-account settings of one account.
func (d *DB) SaveOverrides(ctx context.Context, id string, o Overrides) error {
	res, err := d.sql.ExecContext(ctx, "UPDATE accounts SET set_monitor=?,set_five_threshold=?,set_seven_threshold=?,set_mode=?,set_release=? WHERE id=?",
		o.Monitor, o.FiveThreshold, o.SevenThreshold, o.Mode, o.Release, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// AddSnapshots stores one polling cycle in a single transaction.
func (d *DB) AddSnapshots(ctx context.Context, list []Snapshot) error {
	if len(list) == 0 {
		return nil
	}
	return d.tx(ctx, func(tx *sql.Tx) error {
		st, err := tx.PrepareContext(ctx, "INSERT INTO snapshots(account_id,at,five_util,five_reset,seven_util,seven_reset,state,reason) VALUES(?,?,?,?,?,?,?,?)")
		if err != nil {
			return err
		}
		defer st.Close()
		for _, s := range list {
			if _, err := st.ExecContext(ctx, s.AccountID, ms(s.At), s.FiveUtil, ms(s.FiveReset), s.SevenUtil, ms(s.SevenReset), s.State, s.Reason); err != nil {
				return err
			}
		}
		return nil
	})
}

// Filter narrows history queries. Zero values mean "no restriction".
type Filter struct {
	AccountID string
	From, To  time.Time
	Limit     int
}

func (f Filter) where(col string) (string, []any) {
	cond, args := []string{"1=1"}, []any{}
	if f.AccountID != "" {
		cond, args = append(cond, "account_id=?"), append(args, f.AccountID)
	}
	if !f.From.IsZero() {
		cond, args = append(cond, col+">=?"), append(args, ms(f.From))
	}
	if !f.To.IsZero() {
		cond, args = append(cond, col+"<?"), append(args, ms(f.To))
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	return " WHERE " + strings.Join(cond, " AND ") + " ORDER BY " + col + " DESC, id DESC LIMIT ?", append(args, limit)
}

func collect[T any](ctx context.Context, d *DB, query string, args []any, scan func(*sql.Rows) (T, error)) ([]T, error) {
	rows, err := d.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Snapshots returns history, newest first.
func (d *DB) Snapshots(ctx context.Context, f Filter) ([]Snapshot, error) {
	w, args := f.where("at")
	return collect(ctx, d, "SELECT account_id,at,five_util,five_reset,seven_util,seven_reset,state,reason FROM snapshots"+w, args, func(r *sql.Rows) (Snapshot, error) {
		var s Snapshot
		var t, r5, r7 int64
		err := r.Scan(&s.AccountID, &t, &s.FiveUtil, &r5, &s.SevenUtil, &r7, &s.State, &s.Reason)
		s.At, s.FiveReset, s.SevenReset = at(t), at(r5), at(r7)
		return s, err
	})
}

// SnapshotPeaks returns the highest usage per account in consecutive steps
// starting at f.From. Long periods hold too many rows to load for a chart.
func (d *DB) SnapshotPeaks(ctx context.Context, f Filter, step time.Duration) ([]Snapshot, error) {
	if f.From.IsZero() || step < time.Millisecond {
		return nil, errors.New("snapshot peaks need a start time and a step")
	}
	cond, args := "at>=?", []any{step.Milliseconds(), ms(f.From), step.Milliseconds(), ms(f.From)}
	if !f.To.IsZero() {
		cond, args = cond+" AND at<?", append(args, ms(f.To))
	}
	if f.AccountID != "" {
		cond, args = cond+" AND account_id=?", append(args, f.AccountID)
	}
	return collect(ctx, d, "SELECT account_id,?*((at-?)/?) AS off,MAX(five_util),MAX(seven_util) FROM snapshots WHERE "+cond+" GROUP BY account_id,off ORDER BY off", args, func(r *sql.Rows) (Snapshot, error) {
		var s Snapshot
		var off int64
		err := r.Scan(&s.AccountID, &off, &s.FiveUtil, &s.SevenUtil)
		s.At = f.From.Add(time.Duration(off)*time.Millisecond + step/2)
		return s, err
	})
}

// CountSnapshots counts the readings that match f, whatever its limit.
func (d *DB) CountSnapshots(ctx context.Context, f Filter) (int, error) {
	f.Limit = math.MaxInt32
	w, args := f.where("at")
	n, err := collect(ctx, d, "SELECT COUNT(*) FROM (SELECT 1 FROM snapshots"+w+")", args, func(r *sql.Rows) (n int, err error) {
		return n, r.Scan(&n)
	})
	if err != nil {
		return 0, err
	}
	return n[0], nil
}

func (d *DB) Transitions(ctx context.Context, f Filter) ([]Transition, error) {
	w, args := f.where("at")
	return collect(ctx, d, "SELECT account_id,at,from_state,to_state,reason,actor FROM transitions"+w, args, func(r *sql.Rows) (Transition, error) {
		var v Transition
		var t int64
		err := r.Scan(&v.AccountID, &t, &v.From, &v.To, &v.Reason, &v.Actor)
		v.At = at(t)
		return v, err
	})
}

func (d *DB) Cooldowns(ctx context.Context, f Filter) ([]Cooldown, error) {
	w, args := f.where("started_at")
	return collect(ctx, d, "SELECT account_id,kind,started_at,five_reset,seven_reset,ended_at,end_reason FROM cooldowns"+w, args, func(r *sql.Rows) (Cooldown, error) {
		var v Cooldown
		var s, r5, r7, e int64
		err := r.Scan(&v.AccountID, &v.Kind, &s, &r5, &r7, &e, &v.EndReason)
		v.StartedAt, v.FiveReset, v.SevenReset, v.EndedAt = at(s), at(r5), at(r7), at(e)
		return v, err
	})
}

func (d *DB) AddEvent(ctx context.Context, e Event) error {
	_, err := d.sql.ExecContext(ctx, "INSERT INTO events(at,level,kind,account_id,message) VALUES(?,?,?,?,?)", ms(e.At), e.Level, e.Kind, e.AccountID, e.Message)
	return err
}

func (d *DB) Events(ctx context.Context, f Filter) ([]Event, error) {
	w, args := f.where("at")
	return collect(ctx, d, "SELECT at,level,kind,account_id,message FROM events"+w, args, func(r *sql.Rows) (Event, error) {
		var v Event
		var t int64
		err := r.Scan(&t, &v.Level, &v.Kind, &v.AccountID, &v.Message)
		v.At = at(t)
		return v, err
	})
}

// AddUsage adds counters to those already stored.
func (d *DB) AddUsage(ctx context.Context, list []Usage) error {
	if len(list) == 0 {
		return nil
	}
	return d.tx(ctx, func(tx *sql.Tx) error {
		for _, u := range list {
			if _, err := tx.ExecContext(ctx, `INSERT INTO usage(hour,account_id,model,tier,requests,input,cache_write_5m,cache_write_1h,cache_read,output)
VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO UPDATE SET requests=requests+excluded.requests,input=input+excluded.input,
cache_write_5m=cache_write_5m+excluded.cache_write_5m,cache_write_1h=cache_write_1h+excluded.cache_write_1h,
cache_read=cache_read+excluded.cache_read,output=output+excluded.output`,
				ms(u.Hour), u.AccountID, u.Model, u.Tier, u.Requests, u.Input, u.CacheWrite5m, u.CacheWrite1h, u.CacheRead, u.Output); err != nil {
				return err
			}
		}
		return nil
	})
}

// Usage sums the counters of a period per account, model and price tier. The
// hour in which the period starts counts in full. f.Limit does not apply.
func (d *DB) Usage(ctx context.Context, f Filter) ([]Usage, error) {
	cond, args := "hour>=?", []any{ms(f.From.Truncate(time.Hour))}
	if !f.To.IsZero() {
		cond, args = cond+" AND hour<?", append(args, ms(f.To))
	}
	if f.AccountID != "" {
		cond, args = cond+" AND account_id=?", append(args, f.AccountID)
	}
	return collect(ctx, d, `SELECT MIN(hour),account_id,model,tier,SUM(requests),SUM(input),SUM(cache_write_5m),SUM(cache_write_1h),SUM(cache_read),SUM(output)
FROM usage WHERE `+cond+" GROUP BY account_id,model,tier ORDER BY account_id,model,tier", args, func(r *sql.Rows) (Usage, error) {
		var u Usage
		var h int64
		err := r.Scan(&h, &u.AccountID, &u.Model, &u.Tier, &u.Requests, &u.Input, &u.CacheWrite5m, &u.CacheWrite1h, &u.CacheRead, &u.Output)
		u.Hour = at(h)
		return u, err
	})
}

// Prune deletes history older than cutoff. Open cooldowns are kept, and so are
// the token counters: they are small and add up to an all-time total.
func (d *DB) Prune(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	err := d.tx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			"DELETE FROM snapshots WHERE at<?", "DELETE FROM transitions WHERE at<?",
			"DELETE FROM events WHERE at<?", "DELETE FROM cooldowns WHERE ended_at>0 AND ended_at<?",
		} {
			res, err := tx.ExecContext(ctx, q, ms(cutoff))
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			total += n
		}
		return nil
	})
	return total, err
}

// Meta reads a small key/value entry. A missing key returns "".
func (d *DB) Meta(ctx context.Context, key string) (string, error) {
	var v string
	err := d.sql.QueryRowContext(ctx, "SELECT value FROM meta WHERE key=?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (d *DB) SetMeta(ctx context.Context, key, value string) error {
	_, err := d.sql.ExecContext(ctx, "INSERT INTO meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, value)
	return err
}
