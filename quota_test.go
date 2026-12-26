package main

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func headerFromPairs(pairs ...string) http.Header {
	h := make(http.Header)
	for i := 0; i+1 < len(pairs); i += 2 {
		h.Add(pairs[i], pairs[i+1])
	}
	return h
}

func TestParseCodexQuotaHeadersPremiumPrimaryAndSecondary(t *testing.T) {
	headers := headerFromPairs(
		"X-Codex-Active-Limit", "premium",
		"X-Codex-Plan-Type", "pro",
		"X-Codex-Primary-Used-Percent", "42.5",
		"X-Codex-Primary-Window-Minutes", "300",
		"X-Codex-Primary-Reset-At", "1787588999",
		"X-Codex-Primary-Reset-After-Seconds", "1234",
		"X-Codex-Secondary-Used-Percent", "9",
		"X-Codex-Secondary-Window-Minutes", "10080",
		"X-Codex-Secondary-Reset-At", "1788000000",
	)
	result := parseCodexQuotaHeaders(headers)
	if !result.HasQuotaHeaders {
		t.Fatal("HasQuotaHeaders = false")
	}
	if result.ModelScoped {
		t.Fatalf("unexpected model scoped result: %+v", result)
	}
	if result.ActiveLimit != "premium" || result.PlanType != "pro" {
		t.Fatalf("active/plan = %q/%q", result.ActiveLimit, result.PlanType)
	}
	if len(result.BaseWindows) != 2 {
		t.Fatalf("BaseWindows len = %d, want 2", len(result.BaseWindows))
	}
	if result.AccountFiveHour == nil {
		t.Fatal("AccountFiveHour is nil")
	}
	w := result.AccountFiveHour
	if w.Source != "primary" || w.WindowMinutes != 300 || w.ResetAtUnix != 1787588999 || w.ResetAfterSeconds != 1234 {
		t.Fatalf("selected window = %+v", w)
	}
	if w.UsedPercent == nil || *w.UsedPercent != 42.5 {
		t.Fatalf("used percent = %v", w.UsedPercent)
	}
}

func TestParseCodexQuotaHeadersResetAfterFallback(t *testing.T) {
	headers := headerFromPairs(
		"X-Codex-Active-Limit", "premium",
		"X-Codex-Primary-Window-Minutes", "300",
		"X-Codex-Primary-Reset-After-Seconds", "1800",
	)
	result := parseCodexQuotaHeaders(headers)
	if result.AccountFiveHour == nil {
		t.Fatal("AccountFiveHour is nil")
	}
	if result.AccountFiveHour.ResetAtUnix != 0 || result.AccountFiveHour.ResetAfterSeconds != 1800 {
		t.Fatalf("window = %+v", result.AccountFiveHour)
	}
	now := time.Unix(1_700_000_000, 0).UTC()
	next, ok := nextRunFromWindow(now, *result.AccountFiveHour, 2*time.Second)
	if !ok {
		t.Fatal("nextRunFromWindow() ok = false")
	}
	want := now.Add(1800*time.Second + 2*time.Second)
	if !next.Equal(want) {
		t.Fatalf("next = %s, want %s", next, want)
	}
}

func TestParseCodexQuotaHeadersRejectsModelScopedActiveLimit(t *testing.T) {
	headers := headerFromPairs(
		"X-Codex-Active-Limit", "codex_bengalfox",
		"X-Codex-Plan-Type", "pro",
		"X-Codex-Primary-Used-Percent", "2",
		"X-Codex-Primary-Window-Minutes", "10080",
		"X-Codex-Primary-Reset-At", "1782951970",
		"X-Codex-Bengalfox-Primary-Used-Percent", "2",
		"X-Codex-Bengalfox-Primary-Window-Minutes", "10080",
		"X-Codex-Bengalfox-Primary-Reset-At", "1782951970",
	)
	result := parseCodexQuotaHeaders(headers)
	if !result.ModelScoped {
		t.Fatalf("ModelScoped = false, result=%+v", result)
	}
	if result.ModelScopedLimit != "bengalfox" {
		t.Fatalf("ModelScopedLimit = %q, want bengalfox", result.ModelScopedLimit)
	}
	if result.AccountFiveHour != nil {
		t.Fatalf("AccountFiveHour = %+v, want nil for model scoped limit", result.AccountFiveHour)
	}
	if len(result.NamedFamilies["bengalfox"]) != 1 {
		t.Fatalf("NamedFamilies = %+v", result.NamedFamilies)
	}
}

func TestParseCodexQuotaHeadersNormalizesLimitIdentifier(t *testing.T) {
	headers := headerFromPairs(
		"X-Codex-Active-Limit", "codex-bengal-fox",
		"X-Codex-Bengal_Fox-Primary-Window-Minutes", "300",
		"X-Codex-Bengal_Fox-Primary-Reset-At", "1782951970",
	)
	result := parseCodexQuotaHeaders(headers)
	if !result.ModelScoped || result.ModelScopedLimit != "bengal_fox" {
		t.Fatalf("ModelScoped=%v limit=%q", result.ModelScoped, result.ModelScopedLimit)
	}
}

func TestParseCodexQuotaHeadersNamedFamilyWithoutMatchingActiveLimit(t *testing.T) {
	headers := headerFromPairs(
		"X-Codex-Active-Limit", "premium",
		"X-Codex-Primary-Window-Minutes", "300",
		"X-Codex-Primary-Reset-At", "1782951970",
		"X-Codex-Bengalfox-Primary-Window-Minutes", "10080",
		"X-Codex-Bengalfox-Primary-Reset-At", "1782951970",
	)
	result := parseCodexQuotaHeaders(headers)
	if result.ModelScoped {
		t.Fatalf("ModelScoped = true with active limit premium")
	}
	if result.AccountFiveHour == nil || result.AccountFiveHour.WindowMinutes != 300 {
		t.Fatalf("AccountFiveHour = %+v", result.AccountFiveHour)
	}
}

func TestParseCodexQuotaHeadersSelectsSecondaryFiveHour(t *testing.T) {
	headers := headerFromPairs(
		"X-Codex-Active-Limit", "premium",
		"X-Codex-Primary-Window-Minutes", "10080",
		"X-Codex-Primary-Reset-At", "1782951970",
		"X-Codex-Secondary-Window-Minutes", "300",
		"X-Codex-Secondary-Reset-At", "1782951971",
	)
	result := parseCodexQuotaHeaders(headers)
	if result.AccountFiveHour == nil || result.AccountFiveHour.Source != "secondary" {
		t.Fatalf("AccountFiveHour = %+v", result.AccountFiveHour)
	}
}

func TestParseCodexQuotaHeadersMissingWindowCases(t *testing.T) {
	noHeaders := parseCodexQuotaHeaders(http.Header{"Content-Type": {"application/json"}})
	if noHeaders.HasQuotaHeaders || noHeaders.AccountFiveHour != nil {
		t.Fatalf("no headers result = %+v", noHeaders)
	}
	noFiveHour := parseCodexQuotaHeaders(headerFromPairs(
		"X-Codex-Active-Limit", "premium",
		"X-Codex-Primary-Window-Minutes", "10080",
		"X-Codex-Primary-Reset-At", "1782951970",
	))
	if !noFiveHour.HasQuotaHeaders || noFiveHour.AccountFiveHour != nil {
		t.Fatalf("no five hour result = %+v", noFiveHour)
	}
	missingReset := parseCodexQuotaHeaders(headerFromPairs(
		"X-Codex-Primary-Window-Minutes", "300",
	))
	if missingReset.AccountFiveHour != nil {
		t.Fatalf("missingReset AccountFiveHour = %+v", missingReset.AccountFiveHour)
	}
}

func TestParseCodexQuotaHeadersMillisecondResetAt(t *testing.T) {
	headers := headerFromPairs(
		"X-Codex-Primary-Window-Minutes", "300",
		"X-Codex-Primary-Reset-At", "1787588999000",
		"X-Codex-Primary-Used-Percent", "NaN",
	)
	result := parseCodexQuotaHeaders(headers)
	if result.AccountFiveHour == nil || result.AccountFiveHour.ResetAtUnix != 1787588999 {
		t.Fatalf("window = %+v", result.AccountFiveHour)
	}
	if result.AccountFiveHour.UsedPercent != nil {
		t.Fatalf("UsedPercent = %v, want nil for invalid value", *result.AccountFiveHour.UsedPercent)
	}
}

func TestNextRunFromWindowEdgeCases(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	past := quotaWindow{Source: "primary", WindowMinutes: 300, ResetAtUnix: now.Add(-time.Hour).Unix()}
	next, ok := nextRunFromWindow(now, past, 2*time.Second)
	if !ok {
		t.Fatal("past reset ok = false")
	}
	want := now.Add(5*time.Hour + 2*time.Second)
	if !next.Equal(want) {
		t.Fatalf("past reset next = %s, want %s", next, want)
	}
	mixed := quotaWindow{
		Source:            "primary",
		WindowMinutes:     300,
		ResetAtUnix:       now.Add(10 * time.Minute).Unix(),
		ResetAfterSeconds: 20 * 60,
	}
	next, ok = nextRunFromWindow(now, mixed, 0)
	if !ok {
		t.Fatal("mixed ok = false")
	}
	if !next.Equal(now.Add(20 * time.Minute)) {
		t.Fatalf("mixed next = %s, want %s", next, now.Add(20*time.Minute))
	}
}

func TestNormalizeLimitIdentifier(t *testing.T) {
	cases := map[string]string{
		"codex_bengalfox":    "codex-bengalfox",
		" Codex-Bengal_Fox ": "codex-bengal-fox",
		"":                   "",
	}
	for in, want := range cases {
		if got := normalizeLimitIdentifier(in); got != want {
			t.Errorf("normalizeLimitIdentifier(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRetryBackoff(t *testing.T) {
	base := 60 * time.Second
	max := 1800 * time.Second
	wants := []time.Duration{60 * time.Second, 120 * time.Second, 240 * time.Second, 480 * time.Second, 960 * time.Second, 1800 * time.Second, 1800 * time.Second}
	for i, want := range wants {
		if got := retryBackoff(i+1, base, max); got != want {
			t.Errorf("retryBackoff(%d) = %s, want %s", i+1, got, want)
		}
	}
	if got := retryBackoff(1000, base, max); got != max {
		t.Errorf("retryBackoff(1000) = %s, want %s", got, max)
	}
}

func TestModelScopedParkReasonMentionsFamily(t *testing.T) {
	reason := modelScopedParkReason(quotaParseResult{ActiveLimit: "codex_bengalfox", ModelScopedLimit: "bengalfox"})
	if !strings.Contains(reason, "codex_bengalfox") || !strings.Contains(reason, "bengalfox") {
		t.Fatalf("reason = %q", reason)
	}
}

func TestParseCodexQuotaHeadersModelScopedWithoutNamedHeaders(t *testing.T) {
	headers := headerFromPairs(
		"X-Codex-Active-Limit", "codex_bengalfox",
		"X-Codex-Plan-Type", "pro",
		"X-Codex-Primary-Used-Percent", "2",
		"X-Codex-Primary-Window-Minutes", "300",
		"X-Codex-Primary-Reset-At", "1782951970",
	)
	result := parseCodexQuotaHeaders(headers)
	if !result.ModelScoped || result.ModelScopedLimit != "" {
		t.Fatalf("ModelScoped=%v limit=%q, want model-scoped without family", result.ModelScoped, result.ModelScopedLimit)
	}
	if result.AccountFiveHour != nil {
		t.Fatalf("AccountFiveHour = %+v, want nil for model-scoped active limit", result.AccountFiveHour)
	}
}

func TestParseCodexQuotaHeadersModelScopedWithIncompleteNamedFamily(t *testing.T) {
	headers := headerFromPairs(
		"X-Codex-Active-Limit", "codex_bengalfox",
		"X-Codex-Primary-Window-Minutes", "300",
		"X-Codex-Primary-Reset-At", "1782951970",
		"X-Codex-Bengalfox-Primary-Used-Percent", "2",
	)
	result := parseCodexQuotaHeaders(headers)
	if !result.ModelScoped || result.ModelScopedLimit != "bengalfox" {
		t.Fatalf("ModelScoped=%v limit=%q, want model-scoped with observed family", result.ModelScoped, result.ModelScopedLimit)
	}
	if result.AccountFiveHour != nil {
		t.Fatalf("AccountFiveHour = %+v, want nil for model-scoped active limit", result.AccountFiveHour)
	}
}

func TestParseCodexQuotaHeadersMetadataOnlyCountsAsQuotaHeaders(t *testing.T) {
	result := parseCodexQuotaHeaders(headerFromPairs(
		"X-Codex-Active-Limit", "premium",
		"X-Codex-Plan-Type", "pro",
	))
	if !result.HasQuotaHeaders {
		t.Fatal("HasQuotaHeaders = false, want true for metadata-only quota headers")
	}
	if result.AccountFiveHour != nil {
		t.Fatalf("AccountFiveHour = %+v, want nil", result.AccountFiveHour)
	}
}

func TestParseCodexQuotaHeadersBoundsResetTiming(t *testing.T) {
	cases := []struct {
		name    string
		headers http.Header
	}{
		{
			name: "reset after overflow",
			headers: headerFromPairs(
				"X-Codex-Primary-Window-Minutes", "300",
				"X-Codex-Primary-Reset-After-Seconds", "18446744074",
			),
		},
		{
			name: "reset at year over 9999",
			headers: headerFromPairs(
				"X-Codex-Primary-Window-Minutes", "300",
				"X-Codex-Primary-Reset-At", "253402300800",
			),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := parseCodexQuotaHeaders(tc.headers)
			if result.AccountFiveHour != nil {
				t.Fatalf("AccountFiveHour = %+v, want nil for out-of-range reset", result.AccountFiveHour)
			}
		})
	}
	now := time.Unix(1_700_000_000, 0).UTC()
	window := quotaWindow{
		Source:            "primary",
		WindowMinutes:     300,
		ResetAfterSeconds: maxQuotaResetAfterSeconds + 1,
	}
	if next, ok := nextRunFromWindow(now, window, 0); ok {
		t.Fatalf("nextRunFromWindow() = %s, true; want false for oversized reset-after", next)
	}
	maxWindow := quotaWindow{
		Source:        "primary",
		WindowMinutes: 300,
		ResetAtUnix:   maxQuotaResetAtUnix,
	}
	if next, ok := nextRunFromWindow(now, maxWindow, 10*time.Minute); ok {
		t.Fatalf("nextRunFromWindow() = %s, true; want false when fire delay crosses year 9999", next)
	}
}

func TestTruncateMessagePreservesUTF8(t *testing.T) {
	raw := strings.Repeat("é", 300)
	got := truncateMessage(raw, 512)
	if len(got) > 512 {
		t.Fatalf("len(truncateMessage) = %d, want <= 512", len(got))
	}
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "...") {
		t.Fatalf("truncateMessage produced invalid/truncated UTF-8: %q", got)
	}
	for limit := 1; limit <= 7; limit++ {
		short := truncateMessage("ééééé", limit)
		if !utf8.ValidString(short) || len(short) > limit {
			t.Fatalf("truncateMessage(limit=%d) = %q (len %d), want valid <= limit", limit, short, len(short))
		}
		if limit > 3 && !strings.HasSuffix(short, "...") {
			t.Fatalf("truncateMessage(limit=%d) = %q, want ellipsis suffix", limit, short)
		}
	}
}

func TestParseCodexQuotaHeadersIgnoresNonQuotaHeaders(t *testing.T) {
	a := parseCodexQuotaHeaders(headerFromPairs(
		"X-Codex-Active-Limit", "premium",
		"X-Codex-Primary-Window-Minutes", "300",
		"X-Codex-Primary-Reset-At", "1782951970",
		"X-Other", "300",
	))
	b := parseCodexQuotaHeaders(headerFromPairs(
		"X-Codex-Primary-Window-Minutes", "300",
		"X-Codex-Primary-Reset-At", "1782951970",
		"X-Codex-Active-Limit", "premium",
	))
	if a.ActiveLimit != b.ActiveLimit || !reflect.DeepEqual(a.AccountFiveHour, b.AccountFiveHour) {
		t.Fatalf("header order/name changed result: %+v vs %+v", a, b)
	}
}
