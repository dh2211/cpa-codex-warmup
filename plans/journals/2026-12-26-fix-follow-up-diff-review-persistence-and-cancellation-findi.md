---
title: Fix follow-up diff review persistence and cancellation findings
date: 2026-12-26
summary: "Fixed four diff-review findings: conditional last_state_error clearing, pending outcome retry with backoff, stopping non-2xx cancellation, and missing regression paths."
---

# Fix follow-up diff review persistence and cancellation findings

## What happened
A follow-up review of the pending diff found four issues:
- `reconcile` cleared `last_state_error` even when `UpdateIfChanged` persisted nothing.
- Failed result/failure/interruption state writes left the persisted lease blocking retries for `lease_seconds`.
- Non-2xx/zero responses received while stopping were recorded as upstream failures.
- UTF-8 truncation and non-quiesced reconfigure rollback tests did not exercise their intended branches.

## Decision
- Clear `last_state_error` from reconcile only when a state write was actually committed.
- Queue failed warmup outcome updates in memory and retry them with scheduler retry backoff before dispatching new work.
- Treat non-2xx responses during stopping as interruption/cancellation.
- Expand UTF-8 truncation coverage for limits 1..7 and add a test that failed reconfigure without quiesce restarts the old service with the old model.
- Documented the state-write retry behavior in README.

## Verification
`gofmt -l *.go`, `go vet ./...`, `go test -count=1 -race ./...`, `go test -count=5 ./...`, `go test -tags cpa_v2_only -count=1 -race ./...`, and both C-shared builds pass.

> Historical work record — not durable authority. Prefer docs/specs/ADRs for current decisions.
