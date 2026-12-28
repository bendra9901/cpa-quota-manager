# CPA Quota Manager

[Bahasa Indonesia](README.md)

A Claude quota guard for [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (CPA) on Windows. When a Claude account reaches your 5-hour or 7-day limit (for example 60 % and 80 %), it leaves the rotation. It returns once its usage is **verified** to be below the limits again.

- **CPA plugin** (recommended): runs inside CLIProxyAPI, so there is no second program to keep alive. Accounts are skipped, not disabled.
- **Standalone program**: one `.exe` next to CLIProxyAPI, for CPA versions without plugin support.
- Optional [balancing](#balance-usage): the account with the lowest 7-day usage is used first, so that no account sits idle.
- [Tokens and cost](#tokens-and-cost): the total tokens used and their value in dollars, per model and account (plugin only).
- Local web dashboard and CLI for limits, usage and history.
- OAuth tokens are never read, copied or logged. The management key is encrypted with DPAPI.

> [!NOTE]
> A community project, not affiliated with CLIProxyAPI or Anthropic.

## Install the plugin

You need Windows 10/11 x64 and CLIProxyAPI v8 with a management secret key. Tested with CLIProxyAPI v8.1.36.

1. Download `cpa-quota-manager-…-windows-amd64.zip` from [Releases](https://github.com/bendra9901/cpa-quota-manager/releases/latest) and extract it.
2. Make sure CLIProxyAPI is running.
3. Double-click **`Install.cmd`**.

The script finds CLIProxyAPI, asks for the management key (your CPA panel password), copies the plugin, and asks before it adds a `plugins` section to `config.yaml`. It makes a backup first. A running CLIProxyAPI loads the plugin without a restart.

```powershell
cd "$env:LOCALAPPDATA\Programs\CPAQuotaManager"
.\cpa-quota-manager status
.\cpa-quota-manager dashboard      # prints a one-time sign-in link
```

To only watch at first, run `.\cpa-quota-manager config set quota.monitor_only true`.

Manual setup: run `scripts\install.ps1` and `cpa-quota-manager config set-key`, copy `dist\cpa-quota-manager.dll` to CPA's `plugins` folder without renaming it, and add this to CPA's `config.yaml`:

```yaml
plugins:
  enabled: true
  dir: 'C:\path\to\CLIProxyAPI\plugins'
  configs:
    cpa-quota-manager:
      enabled: true
      priority: 1
```

- **Update:** run the new `Install.cmd`, then restart CLIProxyAPI.
- **Switch off:** set the plugin's `enabled` to `false`. All accounts return to the rotation at once.
- **Remove:** delete the section and the DLL, then run `scripts\uninstall.ps1`.

> [!IMPORTANT]
> If [balancing](#balance-usage) is on, switch it off and wait until `status` shows `Balancing  off` before you switch off or remove the plugin. Otherwise CLIProxyAPI keeps using the last order while nothing enforces your limits.

Like every CPA plugin, it runs inside the CLIProxyAPI process. Install it only if you trust the source, or build it yourself.

## Balance usage

CLIProxyAPI spreads the *number of requests* evenly, but the quota usage can still drift apart. With balancing, the account with the lowest 7-day usage is used first:

```powershell
cpa-quota-manager config set balance.enabled true
cpa-quota-manager config set balance.min_gap 2   # optional, 1 to 50 points
```

Another account takes over once the one in use is `min_gap` points or more above the lowest, reaches a limit or cannot be used. This is decided at every usage check.

It works through the `priority` of your Claude accounts in CLIProxyAPI, so priorities you change yourself are overwritten while it is on. Switching it off restores them at the next check; `status` then shows `Balancing  off`. Do that before you switch off or remove Quota Manager, with `monitor_only` off.

## Tokens and cost

The plugin adds up the tokens of every Claude request that goes through CLIProxyAPI, and values them at Anthropic's API prices. The dashboard shows the total on **Overview** and a breakdown per model and account on **Usage analytics**; `cpa-quota-manager status` has the total as well.

- The dollar amount is **what the same tokens would cost on the API**, not your bill. A Claude subscription has a fixed price.
- Counting starts when this version is installed. Requests that do not go through CLIProxyAPI, and other providers, are not counted.
- Cache writes and reads, fast mode and Haiku 5.5's long-prompt price are included. Charges besides tokens, such as web search, and the surcharge for US-only processing are not, because CLIProxyAPI does not report them to plugins.
- Prices are from [Anthropic's price list](https://platform.claude.com/docs/en/about-claude/pricing) of 28 December 2026 and are built in. Tokens of a model without a known price are counted and listed separately.
- The standalone program cannot count tokens: CLIProxyAPI only reports them to plugins.
- To go back to 1.2.0 or older later, back up `data\quota.db` first. Older versions refuse the updated database.

## Common commands

```powershell
cpa-quota-manager accounts                                   # state of every account
cpa-quota-manager quota --refresh                            # usage now
cpa-quota-manager config set quota.five_hour.threshold 55
cpa-quota-manager accounts set me@example.com --five 40      # limit for one account
cpa-quota-manager accounts enable me@example.com
cpa-quota-manager logs --events
```

Run `cpa-quota-manager help` for all commands. The standalone program is started with `cpa-quota-manager start --background`; unlike the plugin, it really disables accounts in CLIProxyAPI.

## Limits

- Usage is checked every 3 minutes, so a limit can be passed slightly between two checks.
- If every account is over its limit, CLIProxyAPI answers *no auth available* until one resets.
- Anthropic's usage endpoint is not publicly documented. If it changes, accounts show *Unknown* or *Error* and are left alone.
- The executables are not code-signed, so SmartScreen may warn.

## Build

Go 1.27 or newer, plus a C compiler for the plugin (gcc or clang in `PATH`, or [llvm-mingw](https://github.com/mstorsjo/llvm-mingw/releases) in `%LOCALAPPDATA%\Programs\llvm-mingw`):

```powershell
powershell -ExecutionPolicy Bypass -File .\scripts\build-windows.ps1
```

The detailed documentation is in Indonesian: [README](README.md), [troubleshooting](docs/TROUBLESHOOTING.md), [integration](docs/INTEGRATION.md).

## License

[MIT](LICENSE). Third-party components: [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
