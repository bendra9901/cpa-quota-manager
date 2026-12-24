-- All timestamps are Unix milliseconds in UTC. 0 means "not set".
CREATE TABLE accounts (
    id                   TEXT PRIMARY KEY,
    name                 TEXT NOT NULL,
    auth_index           TEXT NOT NULL DEFAULT '',
    email                TEXT NOT NULL DEFAULT '',
    plan                 TEXT NOT NULL DEFAULT '',
    present              INTEGER NOT NULL DEFAULT 1,
    remote_disabled      INTEGER NOT NULL DEFAULT 0,
    requires_sign_in     INTEGER NOT NULL DEFAULT 0,

    state                TEXT NOT NULL,
    prev_state           TEXT NOT NULL DEFAULT '',
    reason               TEXT NOT NULL DEFAULT '',
    owner                TEXT NOT NULL DEFAULT '',
    pending_op           TEXT NOT NULL DEFAULT '',
    pending_at           INTEGER NOT NULL DEFAULT 0,
    pending_state        TEXT NOT NULL DEFAULT '',
    override             INTEGER NOT NULL DEFAULT 0,
    override_until       INTEGER NOT NULL DEFAULT 0,

    cooldown_started_at  INTEGER NOT NULL DEFAULT 0,
    cooldown_five_reset  INTEGER NOT NULL DEFAULT 0,
    cooldown_seven_reset INTEGER NOT NULL DEFAULT 0,

    five_util            REAL,
    five_reset           INTEGER NOT NULL DEFAULT 0,
    seven_util           REAL,
    seven_reset          INTEGER NOT NULL DEFAULT 0,
    last_check_at        INTEGER NOT NULL DEFAULT 0,
    last_success_at      INTEGER NOT NULL DEFAULT 0,
    last_error           TEXT NOT NULL DEFAULT '',
    failures             INTEGER NOT NULL DEFAULT 0,

    -- Per-account overrides. NULL inherits the global setting.
    set_monitor          INTEGER,
    set_five_threshold   REAL,
    set_seven_threshold  REAL,
    set_mode             TEXT,
    set_release          TEXT
);

CREATE TABLE snapshots (
    id          INTEGER PRIMARY KEY,
    account_id  TEXT NOT NULL,
    at          INTEGER NOT NULL,
    five_util   REAL,
    five_reset  INTEGER NOT NULL DEFAULT 0,
    seven_util  REAL,
    seven_reset INTEGER NOT NULL DEFAULT 0,
    state       TEXT NOT NULL,
    reason      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX snapshots_account_at ON snapshots (account_id, at);
CREATE INDEX snapshots_at ON snapshots (at);

CREATE TABLE transitions (
    id         INTEGER PRIMARY KEY,
    account_id TEXT NOT NULL,
    at         INTEGER NOT NULL,
    from_state TEXT NOT NULL,
    to_state   TEXT NOT NULL,
    reason     TEXT NOT NULL,
    actor      TEXT NOT NULL
);
CREATE INDEX transitions_at ON transitions (at);

CREATE TABLE cooldowns (
    id          INTEGER PRIMARY KEY,
    account_id  TEXT NOT NULL,
    kind        TEXT NOT NULL,
    started_at  INTEGER NOT NULL,
    five_reset  INTEGER NOT NULL DEFAULT 0,
    seven_reset INTEGER NOT NULL DEFAULT 0,
    ended_at    INTEGER NOT NULL DEFAULT 0,
    end_reason  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX cooldowns_account ON cooldowns (account_id, started_at);

CREATE TABLE events (
    id         INTEGER PRIMARY KEY,
    at         INTEGER NOT NULL,
    level      TEXT NOT NULL,
    kind       TEXT NOT NULL,
    account_id TEXT NOT NULL DEFAULT '',
    message    TEXT NOT NULL
);
CREATE INDEX events_at ON events (at);

CREATE TABLE meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
