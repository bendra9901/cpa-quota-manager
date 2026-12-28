-- Tokens per hour (the start of it), account, model and price tier. Costs are
-- not stored: they follow from the price list, also for models added to it later.
CREATE TABLE usage (
    hour           INTEGER NOT NULL,
    account_id     TEXT NOT NULL,
    model          TEXT NOT NULL,
    tier           TEXT NOT NULL,
    requests       INTEGER NOT NULL,
    input          INTEGER NOT NULL,
    cache_write_5m INTEGER NOT NULL,
    cache_write_1h INTEGER NOT NULL,
    cache_read     INTEGER NOT NULL,
    output         INTEGER NOT NULL,
    PRIMARY KEY (hour, account_id, model, tier)
) WITHOUT ROWID;
