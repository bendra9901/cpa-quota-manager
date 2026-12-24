# Balance (ratakan kuota) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Send requests to the Claude account with the lowest 7-day usage first, so that usage evens out across accounts.

**Architecture:** At the end of every quota cycle a pure function ranks the accounts; the engine then writes the changed ranks to CLIProxyAPI as credential `priority`. The original priorities and the current main account live in the `meta` table, so they survive a crash and can be restored.

**Tech Stack:** Go 1.27, SQLite, html/template + htmx. No new dependencies.

**Spec:** `docs/superpowers/specs/2026-12-24-ratakan-kuota-design.md`

## Global Constraints

- `balance.enabled` defaults to `false`; `balance.min_gap` is an integer from 1 to 50, default `2`.
- Switch when main's 7-day usage >= lowest eligible 7-day usage + `min_gap`.
- `monitor_only` (setting or start option): no priority is ever written, including restores.
- A failed priority write never affects limit enforcement.
- An account without an original priority is restored to `0`.
- Code, dashboard and CLI text in English; README and docs in Indonesian; README.en in English.
- Tests use the mock server only. Do not commit; the user has not asked for commits.

## Review Focus

- An account added while balancing is on: its own original priority is recorded and it joins the ranking (Task 3).
- Balancing switched off and on again before every restore succeeded: our ranks must not be saved as originals (Task 3).
- Every account cooling down: nothing is written, and no error is reported (Task 3).
- Idle cycles: no writes at all when nothing changed (Task 3).
- Negative or large user priorities, e.g. `-5` and `100`: restored exactly (Task 3).

---

### Task 1: Settings

**Files:** Modify `internal/config/config.go`, `configs/config.example.json`. Test `internal/config/config_test.go`.

**Interfaces — Produces:** `type Balance struct { Enabled bool "json:enabled"; MinGap int "json:min_gap" }`, field `Config.Balance` (`json:"balance"`).

- [ ] Tests: `TestDefaultsAreValidAndSafe` also expects `c.Balance == (Balance{false, 2})`; `TestValidation` gains `"gap 0"` and `"gap 51"`; new `TestBalanceSettings`: a file without a `balance` section loads with the defaults, and `SetPath("balance.min_gap", "3")` / `SetPath("balance.enabled", "true")` take effect.
- [ ] Run `go test ./internal/config`; expect a compile failure.
- [ ] Implement; the validation name is `balance.min_gap`.
- [ ] Run again; expect PASS.

### Task 2: Reading and writing priority

**Files:** Modify `internal/cliproxy/client.go`, `tests/mock/mock.go`. Test `internal/cliproxy/client_test.go`.

**Interfaces — Produces:**
- `Credential.Priority int` (`json:"priority"`; absent means 0)
- `API.SetPriority(ctx context.Context, c Credential, priority int) error`
- Mock: `Account.Priority int`, `Server.Priorities []string` (`"id=3"`), `Server.FailPriority bool` (answers 500)

The request is `PATCH /v8/management/credentials/fields` or `/v0/management/auth-files/fields` with exactly `{"name", "priority"}`. Every other key would be written into the credential file, so `auth_index` must not be sent; the mock answers 400 to any other key.

- [ ] Test: in `TestBothApiGenerations`, `SetPriority(creds[0], 7)` succeeds and the next listing reports 7.
- [ ] Run `go test ./internal/cliproxy`; expect a compile failure. Implement. Expect PASS.

### Task 3: Ranking and applying

**Files:** Create `internal/rotation/balance.go`, `internal/rotation/balance_test.go`. Modify `internal/rotation/engine.go`.

**Interfaces — Consumes:** Tasks 1 and 2. **Produces:**
- `Engine.Balance func() config.Balance`, set by `New` to return the zero value (off)
- `func (e *Engine) BalanceMain(ctx context.Context) (string, error)`: ID of the main account, empty if none
- `type candidate struct { id string; eligible bool; five, seven *float64 }`
- `func rank(list []candidate, main string, gap float64) []string`: all IDs, main first; nil when no candidate is eligible

Rules: eligible = `Present && !RemoteDisabled && !RequiresSignIn`. Usage counts as unknown when never read or when monitoring is off for the account. Order: eligible and known by (seven, five, id), eligible and unknown by id, not eligible by id. Main stays first while it is eligible and either it is known and `seven < lowest + gap`, or no eligible account is known.

State: meta key `balance` = `{"main": id, "original": {id: priority}}`. Save originals before the first write; save `main` after its write succeeded. Write the main account first and stop if that fails; collect the other errors. Priorities are N…1. `Cycle` calls it after the snapshots are stored and joins its error. Events: `balance.switched` with the old and new usage, `balance.restored`.

- [ ] Unit test `TestRank` (table): gap 2 with 13/12 keeps, 14/12 switches; tie goes to the lower 5-hour usage, then ID; main in cooldown is replaced; main reset to 0 stays; unknown comes after known; unknown main yields to a known account; nobody eligible gives nil.
- [ ] Engine tests against the mock: `TestBalanceSwitchesAndRestores` (originals `-5`, `100`, `0`), `TestBalanceIdleWritesNothing`, `TestBalanceLeavesCooldown`, `TestBalanceAllCoolingDown`, `TestBalanceNewAccount`, `TestBalanceOffOnKeepsOriginals`, `TestBalanceSurvivesRestart`, `TestBalanceFailureDoesNotStopEnforcement`, `TestBalanceMonitorOnly`, `TestBalanceUsesLastReading`.
- [ ] Run `go test ./internal/rotation`; expect a compile failure. Implement. Expect PASS.

### Task 4: App, CLI and dashboard

**Files:** Modify `internal/app/app.go`, `internal/cli/cli.go`, `internal/web/server.go`, `web/templates/quota.html`, `web/templates/partials.html`. Test `tests/integration_test.go`.

**Interfaces — Consumes:** `Engine.Balance`, `Engine.BalanceMain`. **Produces:** `Status.Balance struct { Enabled bool; MinGap int; MainID, Main string }` (`json:"balance"`); `Main` is the display name.

- CLI `status` row `Balancing`: `off`, `on - waiting for the first check`, or `on - <main> is used first; switches at a gap of <n> points`.
- Quota page section "Balance usage": checkbox `balance_enabled` "Use the account with the lowest 7-day usage first", number `min_gap` "Switch when the gap reaches (points)", min 1, max 50.
- Account table: tag `Used first` on the main account while balancing is on.

- [ ] Integration test `TestBalance` for both the plugin (`Embed`) and the standalone program: enable through `POST /quota`; the lowest account gets the top priority, `Status.Balance.Main` names it and the overview shows `Used first`; switch off; priorities return.
- [ ] Run `go test ./tests -run TestBalance`; expect FAIL. Implement. Expect PASS.

### Task 5: Documentation and full verification

**Files:** Modify `README.md`, `README.en.md`, `docs/INTEGRATION.md`, `docs/TROUBLESHOOTING.md`.

- [ ] README: what it does, how to switch it on, both settings in the table, and "switch it off before removing the plugin". INTEGRATION: the new endpoint. TROUBLESHOOTING: why the account does or does not switch.
- [ ] `gofmt -l cmd internal migrations tests web` prints nothing; `go vet ./...` and `go test ./...` pass; the plugin DLL and the program build.
- [ ] Confirm in a copy of the CLIProxyAPI v8.1.36 source that the real field handler accepts `{"name","priority"}` and that selection follows the priorities, falling back to the next account when the first is excluded.
