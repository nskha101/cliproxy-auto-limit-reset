# Auto Limit Reset

A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) plugin that spends your banked Claude and Codex limit resets for you.

Anthropic and OpenAI hand out limit resets from time to time: a credit you redeem by hand to clear a usage limit early. They expire, and redeeming one means opening a settings page at the moment you are out of usage. This plugin redeems them on two occasions:

- **You are out of usage.** By default it waits until every account of a provider is limited, so the proxy has nowhere left to send requests, then spends one reset.
- **A reset is about to expire.** An hour before a reset expires, it spends it if doing so gives back a meaningful amount of usage.

It covers Claude subscription accounts and Codex accounts that CLIProxyAPI signs in with OAuth.

## Install

In the CLIProxyAPI management panel, open the plugin store, install **Auto Limit Reset** and enable it.

If the plugin isn't listed in the store yet, add this repository as a store source in `config.yaml` and it will appear there:

```yaml
plugins:
  store-sources:
    - "https://raw.githubusercontent.com/nskha101/cliproxy-auto-limit-reset/main/registry.json"
```

To install by hand, download the zip for your platform from the [latest release](https://github.com/nskha101/cliproxy-auto-limit-reset/releases/latest), put the library from it in your plugins folder and add this to `config.yaml`:

```yaml
plugins:
  enabled: true
  configs:
    auto-limit-reset:
      enabled: true
```

Enabling the plugin lets it spend resets. A reset that has been spent can't be given back, so start with `dry_run: true` if you want to watch what it would do first.

## Settings

Every setting is optional and goes under `plugins.configs.auto-limit-reset`. The management panel shows them as a form.

| Setting | Default | What it does |
| --- | --- | --- |
| `dry_run` | `false` | Log what would be spent without spending anything. |
| `claude_mode` | `all-limited` | When a limit spends a Claude reset. See the modes below. |
| `codex_mode` | `all-limited` | The same choice for Codex. |
| `skip_if_resets_within` | `30m` | Leave a limit alone when it lifts by itself this soon. `off` disables the check. |
| `use_before_expiry` | `1h` | Spend a reset this long before it expires. `off` never spends a reset because of its expiry. |
| `expiry_min_usage_percent` | `20` | Only spend an expiring reset when a window it clears is at least this used. |
| `spend_when_left` | `0` | Count a limit with this many percent or less left as reached, so the reset is spent just before the last account runs out instead of after. `0` waits for the provider to report the limit. See below. |
| `accounts` | all | Limit the plugin to these accounts: email, credential file name or auth index. |
| `max_redeems_per_day` | `2` | Most resets spent on one account in 24 hours. |
| `min_redeem_gap` | `10m` | Shortest time between two resets on one account. |
| `check_interval` | `1m` | How often the rules run. |
| `poll_interval` | `10m` | How often a healthy account's usage is read from the provider. |
| `claude_cli_version` | `2.1.333` | Claude Code version sent to Anthropic. Raise it if accounts show `not eligible for limit resets: cli_version`. |
| `state_dir` | beside the credential files | Absolute folder for history and retry state. |

Durations are written like `30m`, `2h` or `1d`.

### Modes

- `all-limited`: spend one reset once every account of that provider is limited. With one account, that means as soon as it is limited. The reset goes to the account that would otherwise stay limited longest.
- `any-limited`: spend a reset on each account as soon as it is limited, even while others still serve requests.
- `off`: never spend a reset because of a limit. Expiring resets are still spent unless `use_before_expiry` is `off`.

An account counts as limited when any of its usage windows is used up. For Claude that includes the weekly per-model limit, so an account that is out of Fable but not Opus is limited.

### Spending just before the limit

By default the rules wait until the provider reports an account as limited. In `all-limited` mode that means the last account has to hit its limit, and requests fail until the next check spends a reset, up to `check_interval` later.

`spend_when_left: 2` closes that gap: a window with 2% or less left counts as used up, so the reset is spent while the last account still serves requests. You give up those last 2% of the window. An account within 10 points of the setting has its usage read every `check_interval` instead of every `poll_interval`, so the rules see it climb.

Anthropic's usage endpoint allows only a few reads per account every few minutes. When it answers with HTTP 429, the plugin keeps the last reading, waits twice as long before the next read (up to `poll_interval`), and keeps that spacing for later reads near a limit. The status page notes the throttle instead of reporting a failed read.

If a provider won't apply a reset to an account that isn't limited yet, the plugin keeps the reset, stops trying early on that account for an hour, and spends it when the limit arrives.

### Example

Spend Claude resets only when all Claude accounts are out, never touch Codex, and keep expiring resets from being wasted:

```yaml
plugins:
  configs:
    auto-limit-reset:
      enabled: true
      claude_mode: all-limited
      codex_mode: "off"
      skip_if_resets_within: 45m
      use_before_expiry: 2h
```

## How it decides

Each check does this:

1. Lists the Claude and Codex accounts the proxy knows and reads usage and banked resets for any that are due. A healthy account is read every `poll_interval`. An account the proxy has just marked unavailable is read at once.
2. Applies the limit rule for each provider. It only spends when the provider itself reports the account as limited, not on the proxy's cooldown alone.
3. Picks the reset that clears every blocking window and expires soonest. A Claude reset that only clears the Fable limit is not spent on an account blocked by its 5-hour limit.
4. Spends at most one reset per account, then clears the proxy's cooldown for that account so routing resumes straight away.

If the provider gives no clear answer to a redemption, the plugin retries the same request with the same idempotency key, three times at most, and spends nothing else on that account until it is settled.

If your proxy runs with cooldowns disabled (`routing.cooldown.disable-cooling: true`), it never marks an account unavailable, so the plugin notices a limit at the next poll instead of immediately. That can take up to `poll_interval`.

## Status page and API

The plugin adds an **Auto Limit Reset** page to the management panel menu. It shows each account's usage windows, banked resets, what each rule last decided and the history of spent resets. Its "Check now" button runs the rules without spending anything.

The same data is available from the management API:

```sh
curl -H "Authorization: Bearer $MANAGEMENT_KEY" \
  http://127.0.0.1:8317/v0/management/plugins/auto-limit-reset/status

# Run the rules now without spending anything
curl -X POST -H "Authorization: Bearer $MANAGEMENT_KEY" \
  http://127.0.0.1:8317/v0/management/plugins/auto-limit-reset/check
```

Every decision and redemption is also written to the proxy log with the prefix `auto-limit-reset:`.

## Try your settings without the plugin

`cmd/dryrun` runs the same rules against a live proxy through its management API and prints what it would spend. It refuses to send anything but read requests.

```sh
CPA_URL=http://127.0.0.1:8317 CPA_MANAGEMENT_KEY=... go run ./cmd/dryrun [config.yaml]
```

The optional file holds the plugin's settings as plain YAML, the same keys as in the table above.

## What to know before relying on it

- **The endpoints are unofficial.** The plugin calls the same private endpoints the Claude Code and Codex apps use to list and redeem resets. Either company can change them without notice. When a reply is not one the plugin recognises, it stops and logs an error instead of guessing.
- **How it has been tested.** The rules and the request formats are covered by unit tests, and the whole flow has been run inside CLIProxyAPI 8.1.10 against a stand-in provider. Reading usage and resets has been checked against real Claude and Codex accounts. A redemption against a real account had not been observed when this version was released.
- **Account tokens.** The plugin reads each account's access token from the proxy to make these calls. It sends them only to `api.anthropic.com` and `chatgpt.com`.

## Build from source

Go 1.24 or newer and a C compiler are needed, because CLIProxyAPI loads plugins as C shared libraries.

```sh
make test
make build VERSION=0.1.0     # writes dist/auto-limit-reset.{so,dylib,dll}
```

Tagging `v<version>` builds every platform and publishes the release assets the plugin store installs from.

Two settings exist only for testing. `claude_api_base` and `codex_api_base` point the plugin at a stand-in server in place of the real providers.

## License

MIT
