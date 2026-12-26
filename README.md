# Codex Warmup

A native CLIProxyAPI plugin (`codex-warmup`) that sends exactly one pinned warmup request to each Codex auth when its 5-hour quota window resets, then schedules the next warmup from the quota headers returned by that auth.

The plugin targets a specific auth ID rather than relying on round-robin selection. It tracks per-auth state on disk across CLIProxyAPI restarts and parks an auth instead of polling when the response does not expose a usable 300-minute account window.

## Behavior

- Discovers Codex auths through `host.auth.list`. An auth is eligible when its provider/type matches `codex`, it is not disabled, and its status is not `disabled`. `unavailable` and error statuses remain eligible so a reset-time probe can run.
- Sends one warmup using `host.model.execute` with `AuthID` pinned and `ForcedProvider: "codex"`, using the Responses protocol (`openai-response` entry and exit), the configured model/prompt, and `max_output_tokens`.
- On a 2xx response, reads Codex quota headers (`X-Codex-*`). A valid 300-minute account window schedules the next run at `max(reset_at, now + reset_after_seconds) + fire_delay_seconds`; if that candidate is not after the response time, the plugin waits one full 5-hour window before adding `fire_delay_seconds`. The plugin recognizes a 5-hour window in either primary or secondary quota headers.
- Parks the auth (no automatic retries or polling) when:
  - a model-scoped active limit is present (`model_scoped_limit`), such as an `X-Codex-Active-Limit` other than the shared `premium` account limit (for example `codex_bengalfox`);
  - quota headers are absent (`quota_headers_missing`);
  - quota headers exist but no valid 300-minute account window is available (`no_five_hour_window`).
- Failed host calls or non-2xx upstream responses use exponential retry backoff between `retry_base_seconds` and `retry_max_seconds`. Parking is cleared by a successful shared-quota probe or by a manual trigger.
- Persists per-auth history, quota state, `NextRunAt`, parking state, and in-flight leases in a JSON state file using atomic writes. A per-auth lease protects against duplicate warmups across a crash or restart. Changing the probe request shape (model, prompt, protocols, or max output tokens) clears the stored schedule and triggers a fresh probe while preserving history. State-write failures are surfaced as `last_state_error`; failed warmup outcome writes are retried with retry backoff instead of waiting out the persisted lease.
- Manual runs clear parking and future scheduling for the selected auth(s), but never bypass an active in-memory request or an active persisted lease.

## Build

Requires Go (see `go.mod`) and a C compiler for CGO.

```bash
make build
```

This produces `bin/codex-warmup-v0.1.0.so` on Linux (`.dylib` on macOS), exporting both the ABI v1 entry point (`cliproxy_plugin_init`) and the ABI v2 entry point (`cliproxy_plugin_init_v2`).

For an ABI v2-only build:

```bash
make build MODE=v2 BIN_DIR=bin-v2
```

Other targets:

```bash
make test    # go test ./...
make check   # go vet ./... and go test -race ./...
make clean   # remove bin/
```

## Install

1. Copy the built plugin shared library into the CLIProxyAPI plugins directory (must be a `.so`/`.dylib` file, not the intermediate `.h`).
2. Enable plugins and configure the plugin in CLIProxyAPI's config file:

```yaml
plugins:
  enabled: true
  dir: "/path/to/CLIProxyAPI/plugins"
  configs:
    codex-warmup:
      enabled: true
      priority: 1
      model: "gpt-5.4-mini"
      state_file: "~/.cli-proxy-api/codex-warmup-state.json"
      fire_delay_seconds: 2
      reconcile_seconds: 30
      retry_base_seconds: 60
      retry_max_seconds: 1800
      lease_seconds: 300
      startup_delay_milliseconds: 1500
```

The `model` must be available for the host's Codex auths and should use the shared account quota rather than a model-specific quota bucket. Changing quota-affecting probe fields (`model`, `prompt`, `max_output_tokens`) causes the next start/reconfigure to run a fresh probe for each auth.

### Configuration

| Key | Default | Description |
| --- | --- | --- |
| `model` | `gpt-5.4-mini` | Codex Responses model used for warmup. Avoid model-scoped quota models such as `gpt-5.3-codex-spark`. |
| `state_file` | `~/.cli-proxy-api/codex-warmup-state.json` | Persistent JSON state file. `~` expands to the process home directory; relative paths resolve from the proxy working directory. |
| `prompt` | `Reply with OK.` | Small user prompt sent with the warmup request. Changing it triggers a fresh probe. |
| `max_output_tokens` | `16` | Output token cap (16–4096). Changing it triggers a fresh probe. |
| `fire_delay_seconds` | `2` | Delay after the reset time before firing the next warmup (0–300). |
| `reconcile_seconds` | `30` | How often to refresh the host auth list while idle (1–3600). |
| `retry_base_seconds` | `60` | Initial failure backoff (1–86400). |
| `retry_max_seconds` | `1800` | Maximum failure backoff (must be ≥ `retry_base_seconds`, at most 604800). |
| `lease_seconds` | `300` | In-flight lease persisted in the state file (10–86400). |
| `startup_delay_milliseconds` | `1500` | Quiet delay before the first auth reconciliation after startup (0–60000). |

Host-owned keys such as `enabled` and `priority` are handled by CLIProxyAPI and ignored by the plugin config parser.

## Management and dashboard

Mutations use the authenticated management API under `/v0/management/`. The resource dashboard is read-only; because host resource routes are not management-authenticated, it shows only aggregate counters and anonymized per-auth state badges. Use the authenticated status route for per-auth identities, schedules, quota, and error details.

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/v0/management/codex-warmup/status` | JSON status: config, summary counters, and per-auth schedule/history/quota/parking state. |
| `POST` | `/v0/management/codex-warmup/run` | Manually probe one eligible auth via `{"auth_id":"..."}` body or `?auth_id=...`, or all eligible auths when omitted. Returns `202` with `accepted_auth_ids` and `skipped` entries. |
| `GET` | `/v0/resource/plugins/codex-warmup/status` | Redacted read-only HTML dashboard with aggregate counters and anonymized per-auth state badges. |

Management routes use CLIProxyAPI's existing management authentication (`Authorization: Bearer <management-secret>` or `X-Management-Key: <management-secret>`). Manual trigger errors: `404` unknown auth, `409` auth not eligible / in flight / actively leased, `503` runtime not initialized or stopped.

## State and limitations

- The scheduler is built around the 300-minute shared Codex account window. Responses without that window are parked rather than polled on a guessed interval.
- Warmups are real model requests with a small output cap; they use the auth's Codex quota and may consume a small amount of usage.
- Only Codex auths listed by the host with a stable auth ID are tracked and executed. Auth entries without an ID are not executed.
- State is local to one state file and proxy process. Do not point two running CLIProxyAPI instances at the same state file.

## Plugin identity

- ID: `codex-warmup`
- Version: `0.1.0`
- Repository: `https://github.com/dh2211/cpa-codex-warmup`
