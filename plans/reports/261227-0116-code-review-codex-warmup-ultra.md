# Code Review Ultra: codex-warmup (codebase)

- **Target:** `/home/dh/Projects/cpa-codex-warmup` at `cc787044fe681cacca5891a7fe3a3ef2cd789414` (`main`)
- **Mode:** `ak-code-review --ultra codebase` — one Stage 1 spec-compliance pass, five independent Stage 2 quality reviewers in parallel, one final verification gate returning the evidence-validated deduplicated union.
- **Result:** 21 validated findings: 4 High, 4 Medium, 13 Low, 0 Critical. Review-only; no source files were modified.
- **Baseline checks:** `go vet ./...`, `go test -count=1 -race ./...`, dual-ABI C-shared build, and `cpa_v2_only` C-shared build all passed.

## High severity

### V1 — `fiveHourWindowDuration` is 18µs, not 5 hours
- **Location:** `config.go:32`, `quota.go:317-322`, `quota_test.go:192`, `README.md:11`
- **Problem:** `fiveHourWindowDuration = 5 * 60 * 60` is an untyped integer converted to `time.Duration` nanoseconds in `now.Add(...)`, yielding 18µs. A successful response with a past reset falls back to `now + 18µs + fire_delay` instead of one full five-hour window, causing repeated real warmups roughly every `fire_delay_seconds` (about 1ms when set to 0). The test reuses the same constant and masks the unit bug.
- **Impact:** Rapid quota burn and repeated Codex requests on stale response snapshots.
- **Fix:** Define `fiveHourWindowDuration = 5 * time.Hour` and update the test to assert an explicit `5*time.Hour` expectation. Document the past-reset fallback in the README.

### V2 — Unauthenticated resource dashboard exposes PII and internal state
- **Location:** `management.go:42-48,78-79,148-158,286-292,364-390,473-500`, `state.go:25-30`, `runtime.go:130-135`
- **Problem:** The dashboard is registered as a `ResourceRoute` at `/status` under `/v0/resource/plugins/codex-warmup/`. The pinned host serves resource routes without management authentication (`sdk/pluginapi/types.go:2264`; `internal/pluginhost/management.go:706-707`; `internal/api/server_management.go:296-307`), yet the page renders email, label, auth file name, auth ID, provider/status, quota/config, parking reason, last warning, and last error. The authenticated management status JSON exposes the same fields.
- **Impact:** Anyone who can reach the proxy can enumerate Codex account identities and operational/error details without the management secret.
- **Fix:** Remove identifying fields and raw error text from the resource route, or move detailed status behind an authenticated management route. Show only aggregate counters and coarse non-identifying states, and consider `Cache-Control: no-store`.

### V3 — Claim persistence failure causes a 1ms scheduler hot loop
- **Location:** `service.go:151-161,282-284,299-355`, `state.go:181-197`
- **Problem:** `dispatchDue` discards `tryLaunch` errors. When `claim` fails to persist its state update (for example disk full or read-only directory), the transaction rolls back, no lease is stored, the auth stays due, `nextWake` returns `now`, and the loop clamps its wait to 1ms. It then retries the full state write indefinitely with no error recorded.
- **Impact:** Tight CPU and disk churn during persistence failure; the failing state is invisible in status, and warmups never progress.
- **Fix:** Record and expose launch/claim persistence errors, apply a bounded retry or backoff (or pause dispatch) on state-store failure, and avoid hot-looping on deterministic failures.

### V4 — Success and failure state persistence errors are silently discarded
- **Location:** `service.go:429-504,504,507-528`, `state.go:181-197`
- **Problem:** `execute` ignores `errUpdate` from the success update, and `recordFailure` ignores the result of its `store.Update`. On save failure, the lease stays persisted from the claim while the new schedule, quota, failure count, backoff, and error state are rolled back and lost.
- **Impact:** Duplicate warmups after lease expiry, missing retry backoff, lost quota measurements, and no operator-visible persistence error.
- **Fix:** Propagate and surface state-write failures in service status and logs; apply a bounded retry/pause policy so a failed completion cannot silently leave a stale lease. Ensure failure paths record persistence errors rather than dropping them.

## Medium severity

### V5 — Unbounded quota reset values overflow duration math and can break state serialization
- **Location:** `quota.go:146-154,279-297,308-324,695-702`, `state.go:272-275`
- **Problem:** `ResetAfterSeconds` accepts values up to `math.MaxInt` and is multiplied by `time.Second` without overflow checks; for example, `18446744074` wraps to about 290ms and triggers near-immediate rescheduling. `ResetAtUnix` accepts values far beyond year 9999; `time.Time` JSON marshaling fails, so state saves fail and outcomes are lost through V4.
- **Impact:** Malformed or unusual upstream headers can cause repeated warmups, bogus schedules, or persistent state-save failure.
- **Fix:** Bound both values to sensible ranges, use checked duration conversion in `nextRunFromWindow` and `windowResetEstimate`, and reject or park out-of-range windows.

### V6 — Failed reconfigure after quiesce restarts scheduling while status says quiesced
- **Location:** `runtime.go:44-58,78-88`, `state.go:236-262`
- **Problem:** `configure` stops the old service before `ApplyProbeSignature`. If that update fails, the rollback always starts a replacement service from the old config/store even when `rt.quiesced` is true, leaving status `quiesced: true` while a scheduler runs.
- **Impact:** Warmups can resume during a host-requested quiesce and lifecycle state is inconsistent.
- **Fix:** Preserve prior quiesced state during rollback; do not start a scheduler when the runtime was already quiesced. Add a regression test for quiesce plus failed reconfigure.

### V8 — Lifecycle stop/quiesce/shutdown blocks indefinitely on synchronous host calls while holding `rt.mu`
- **Location:** `runtime.go:30-31,48-50,78-88,90-100`, `service.go:80-96,185-194,291-294,405-406`, `host.go:17-20`
- **Problem:** `configure`, `quiesce`, and `shutdown` hold `rt.mu` while `svc.stop()` waits for the scheduler loop and `wg.Wait()`. The loop can be in synchronous `AuthList`, and workers can be in synchronous `ExecuteModel`; neither has cancellation or a timeout. Status and trigger also need `rt.mu`.
- **Impact:** A slow or hung host callback can block management status/trigger and hang plugin reload or shutdown indefinitely.
- **Fix:** Avoid holding `rt.mu` across drain, and add bounded drain/cancellation where the host API allows it so a stuck callback cannot wedge lifecycle RPCs.

### V12 — Model-scoped active-limit detection depends on a valid named-family window
- **Location:** `quota.go:158-190,220-246`, `service.go:445-501`, `README.md:12-15`, `quota_test.go:80-104,118-133`
- **Problem:** `ModelScoped` is set only when `X-Codex-Active-Limit` matches an entry in `NamedFamilies`, and named families are added only when their window headers are fully valid. If a model-family active limit arrives without named-family headers or with incomplete reset timing, the parser falls through to base headers and may schedule from the model bucket or report `no_five_hour_window` instead of `model_scoped_limit`.
- **Impact:** Possible warmups against the wrong quota bucket and misleading parking diagnostics. Production header coupling remains to be confirmed.
- **Fix:** Track observed named-family identifiers independently of window validity, or classify non-account active-limit values conservatively as model-scoped and park. Add tests for missing and incomplete named-family headers.

## Low severity

### V7 — Manual trigger races with reconfigure/quiesce/shutdown
- **Location:** `runtime.go:102-115`, `service.go:763-778`, `management.go:113-128`
- **Problem:** `trigger` snapshots `rt.svc` under lock and calls `svc.Trigger` after unlocking. A concurrent reconfigure can replace the service/store, so the old service can mutate a retired store or return a spurious 503.
- **Fix:** Serialize trigger with lifecycle transitions or validate the service generation before committing.

### V9 — Manual run after shutdown returns 500 instead of documented 503
- **Location:** `runtime.go:102-107`, `management.go:113-128`, `README.md:96`
- **Problem:** A closed runtime returns a plain error that falls into the `500 trigger_failed` branch instead of `503 service_stopped`.
- **Fix:** Return or wrap `errServiceStopped` for the closed state and add an HTTP-level shutdown test.

### V10 — Manual run body treats unknown, misspelled, or null `auth_id` as all-auth
- **Location:** `management.go:99-112`, `service.go:780-820`
- **Problem:** Plain `json.Unmarshal` ignores unknown fields and accepts `null`. `{"authId":"A"}` or `{"auth_id":null}` becomes an empty filter and triggers all eligible auths.
- **Fix:** Use `DisallowUnknownFields`, reject explicit null/non-string values, and distinguish omitted filtering from malformed input with `400`.

### V11 — Test coverage gaps for failure, overflow, model-scoped, lifecycle, and HTTP paths
- **Location:** `quota_test.go:185-195`, `service_test.go:491,572,671,850`, `runtime_test.go:360-373`, `state_test.go:71-114`
- **Problem:** Missing tests for service-level save failures, the `ApplyProbeSignature` rollback branch after stopping the old service, quiesce plus failed reconfigure, duration overflow/far-future timestamps, model-scoped headers without valid named windows, shutdown run status mapping, ABI handlers, and concurrent lifecycle/trigger paths. Negative checks rely on fixed sleeps.
- **Fix:** Add injectable failure paths, table tests for boundary cases, lifecycle/ABI tests, and deterministic synchronization instead of sleeps.

### V13 — Zero host status code is coerced to 200 success
- **Location:** `service.go:418-425`, `README.md:11,16`
- **Problem:** `StatusCode == 0` is treated as `http.StatusOK`, so a malformed host response can clear failure state and park or schedule as a success.
- **Fix:** Treat zero as an invalid host response and record failure/backoff; add zero and negative status tests.

### V14 — Legacy shutdown clears host pointer before draining the runtime
- **Location:** `abi_legacy.go:223-229`, `runtime.go:90-100`, `service.go:80-95,405-406,507-528`
- **Problem:** `cliproxyPluginShutdown` clears `legacyHostPtr` before `runtimeSingleton.shutdown()`. A just-launched warmup that has not yet entered `ExecuteModel` then gets a host-unavailable error that is persisted as a real upstream failure with backoff.
- **Fix:** Drain or mark shutdown before invalidating host access, or classify host-unavailable errors during shutdown as cancellation rather than upstream failure.

### V15 — `truncateMessage` can split multibyte UTF-8
- **Location:** `service.go:573-582`
- **Problem:** Byte slicing at arbitrary offsets can leave invalid UTF-8 in errors, warnings, and quota summaries.
- **Fix:** Truncate on rune boundaries within the byte budget and add a multibyte test.

### V16 — README omits enforced retry upper bounds
- **Location:** `config.go:100-105`, `README.md:79-80`
- **Problem:** The README documents only lower bounds, while parsing enforces `retry_base_seconds <= 86400` and `retry_max_seconds <= 604800`.
- **Fix:** Document the exact accepted ranges in the README and config field descriptions.

### V17 — Reconcile tracks and persists non-Codex and no-ID auths
- **Location:** `service.go:198-245,584-613`, `runtime.go:206-248`, `README.md:9,102`
- **Problem:** Every host auth entry is stored, including non-Codex providers and ID-less entries keyed by `name:` or `auth_index:`, contrary to the documented "only Codex auths with a stable auth ID are tracked" scope. This also expands dashboard/state PII.
- **Fix:** Persist and display only Codex entries with stable IDs, or align README and tests with the intended tracking policy.

### V18 — Metadata-only `X-Codex-*` headers are reported as `quota_headers_missing`
- **Location:** `quota.go:91-100,135-136`, `service.go:483-490`, `README.md:14-15`
- **Problem:** `X-Codex-Active-Limit` and `X-Codex-Plan-Type` return early before `HasQuotaHeaders` is set, so metadata-only responses are misclassified as missing quota headers instead of `no_five_hour_window`.
- **Fix:** Set `HasQuotaHeaders` for any recognized quota metadata header, including limit-name headers.

### V19 — Scheduler reuses stale `now` across reconcile
- **Location:** `service.go:112,142-158,273-284,299-340`
- **Problem:** A single `now` captured before `reconcile` is reused for dispatch, lease creation, next-wake calculation, and sleep calculation, backdating leases by reconcile latency and delaying wake timing.
- **Fix:** Sample the clock again after reconciliation before dispatch and wait calculations.

### V20 — Wake is sent before deferred in-flight release
- **Location:** `service.go:291-295,368-375,733-735,172-181`
- **Problem:** `s.wake()` runs before the deferred `s.release`, so the loop can consume the wake while the auth is still marked in-flight. `nextWake` skips it, potentially delaying dispatch until the next reconcile interval.
- **Fix:** Release the in-flight entry before waking, while preserving cleanup on panic, and add a deterministic wake-order test.

### V21 — Lifecycle `SchemaVersion` is ignored
- **Location:** `plugin.go:13-17,29-40,68-78`; host reference `internal/pluginhost/rpc_client.go:137-147`
- **Problem:** The plugin always returns its compile-time schema version 16 even when the host advertises a lower version. The host rejects a plugin whose returned schema version exceeds its own, so a newer plugin can fail against an older host despite using basic capabilities only.
- **Fix:** Negotiate the returned schema version against `lifecycleRequest.SchemaVersion`, clamped to the plugin's supported version.

## Dropped or narrowed proposals

- **Dropped:** status `due`/`Due` counting in-flight/leased auths — low-value and partly inaccurate because status exposes separate `in_flight` and `lease_active` fields.
- **Dropped:** absence of operational logging/host.log — observability preference rather than a confirmed contract defect; hidden persistence failures are covered by V3 and V4.
- **Narrowed:** the past-reset formula mismatch (Stage 1) is merged into V1; the real defect is the 18µs unit bug.
- **Narrowed:** trigger race and wake/release ordering are confirmed but low-impact narrow races.
- **Narrowed:** the claimed SDK `codex_bengalfox` fixture was not found; the model-scoped logic gap remains V12 with medium confidence.
- **Severity reconciled:** manual-run shutdown mapping, zero-status coercion, tracking-scope deviation, and ABI shutdown ordering are Low; quiesced-reconfigure, overflow, lifecycle blocking, and model-scoped detection are Medium.

## Ranking appendix

Scores are 1–20 quality scores used only to order severity/confidence; the finalizer returns the union, not a winning candidate.

| Rank | Candidate | Score | Confidence | Rationale |
|---:|---|---:|---|---|
| 1 | B | 16/20 | High | Broad, precise coverage; misses V1 and V21. |
| 2 | A | 15/20 | High | Found V1; strong persistence/overflow coverage; misses model-scoped and tracking-scope gaps. |
| 3 | C | 14/20 | High | Strong breadth including tracking scope and metadata headers; misses V1. |
| 4 | E | 13/20 | Medium-High | Unique wake-order and schema-version finds; misses V1 and some spec gaps. |
| 5 | D | 12/20 | High | Good persistence/stale-now coverage; one dropped proposal and narrower recall. |

## Ultra receipt

- Coverage: 24 unique deduplicated proposals before validation; 21 kept; 10 validated findings appeared in exactly one Stage 2 candidate.
- Candidate-level validated counts: A 10/10, B 13/13, C 11/11, D 10/11, E 11/12.

`ultra: union=21/24 single_candidate_only=10`

## Residual limitations

- Static read-only review; no live CLIProxyAPI host or Codex upstream integration was exercised.
- Host/resource-route behavior was checked against the pinned CLIProxyAPI v8.1.38 SDK source, not a running proxy. Model-scoped header variants remain dependent on production upstream behavior.
- No fix plan was generated; several findings share root causes in persistence error handling and lifecycle locking.
