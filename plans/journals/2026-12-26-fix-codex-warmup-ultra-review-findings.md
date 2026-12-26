---
title: Fix codex-warmup ultra review findings
date: 2026-12-26
summary: "Fixed all 21 validated codebase review findings, added regression coverage, and verified race tests and both ABI builds."
---

# Fix codex-warmup ultra review findings

## What happened
The `ak-code-review --ultra codebase` review produced 21 validated findings across correctness, security, persistence, lifecycle, and docs. All findings were fixed in the working tree:
- Fixed the 5-hour fallback unit bug, quota reset bounds/overflow, model-scoped active-limit detection, and zero-status handling.
- Redacted the unauthenticated resource dashboard and added `Cache-Control: no-store`.
- Surfaced state persistence errors, bounded scheduler retry backoff after claim failures, and cleared recovery errors.
- Reworked runtime lifecycle locking to avoid holding `rt.mu` while draining, fixed quiesced rollback and trigger races, and returned 503 after shutdown.
- Hardened manual-run JSON validation, legacy shutdown ordering/cancellation, UTF-8 truncation, Codex-only stable-ID tracking, schema-version negotiation, and README documentation.

## Verification
`gofmt -l *.go`, `go vet ./...`, `go test -count=1 -race ./...`, `go test -count=5 ./...`, and dual-ABI plus `cpa_v2_only` C-shared builds all pass. A follow-up code review found two low-severity issues, both fixed and covered with regression tests.

## Decision
Lifecycle drain still waits on synchronous host callbacks because the host transport exposes no cancellation context; status and trigger no longer block behind that wait, and the limitation is documented.

## Next steps
No commit or push was requested. Remaining lifecycle cancellation would require host API support.

> Historical work record — not durable authority. Prefer docs/specs/ADRs for current decisions.
