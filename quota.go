package main

import (
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	sharedAccountActiveLimit        = "premium"
	maxQuotaResetAfterSeconds       = 30 * 24 * 60 * 60
	maxQuotaResetAtUnix       int64 = 253402300799 // 9999-12-31T23:59:59Z, max RFC3339 year
)

// quotaWindow is one primary or secondary quota window reported by Codex.
type quotaWindow struct {
	Family            string // empty for the unprefixed active-limit family
	Source            string // "primary" or "secondary"
	WindowMinutes     int
	UsedPercent       *float64
	ResetAt           time.Time
	ResetAtUnix       int64
	ResetAfterSeconds int
	Valid             bool
}

// quotaParseResult summarizes the Codex quota headers from one model response.
// The unprefixed X-Codex-Primary/Secondary-* headers describe the active limit,
// which can be the shared account limit ("premium") or a model-specific limit
// (for example codex_bengalfox / GPT-5.3-Codex-Spark). Only an account-scoped
// 5-hour window may drive the shared account warmup schedule.
type quotaParseResult struct {
	ActiveLimit      string
	PlanType         string
	BaseWindows      []quotaWindow
	NamedFamilies    map[string][]quotaWindow
	ModelScoped      bool
	ModelScopedLimit string
	HasQuotaHeaders  bool
	AccountFiveHour  *quotaWindow
}

func parseCodexQuotaHeaders(headers http.Header) quotaParseResult {
	result := quotaParseResult{NamedFamilies: make(map[string][]quotaWindow)}
	if len(headers) == 0 {
		return result
	}

	type headerValue struct {
		name  string
		value string
	}
	allowed := make([]headerValue, 0, len(headers))
	for rawName, values := range headers {
		lower := strings.ToLower(strings.TrimSpace(rawName))
		if !strings.HasPrefix(lower, "x-codex-") {
			continue
		}
		value := ""
		for _, candidate := range values {
			if trimmed := strings.TrimSpace(candidate); trimmed != "" {
				value = trimmed
				break
			}
		}
		if value == "" {
			continue
		}
		allowed = append(allowed, headerValue{name: lower, value: value})
	}
	sort.Slice(allowed, func(i, j int) bool { return allowed[i].name < allowed[j].name })

	windowsByKey := make(map[string]*quotaWindow)
	observedFamilies := make(map[string]struct{})
	baseOrder := make([]string, 0)
	namedOrder := make([]string, 0)
	ensureWindow := func(family, source string) *quotaWindow {
		key := family + "\x00" + source
		if existing := windowsByKey[key]; existing != nil {
			return existing
		}
		window := &quotaWindow{Family: family, Source: source}
		windowsByKey[key] = window
		if family == "" {
			baseOrder = append(baseOrder, key)
		} else {
			observedFamilies[family] = struct{}{}
			namedOrder = append(namedOrder, key)
		}
		return window
	}

	for _, item := range allowed {
		name := item.name
		value := item.value
		switch name {
		case "x-codex-active-limit":
			result.HasQuotaHeaders = true
			result.ActiveLimit = strings.TrimSpace(value)
			continue
		case "x-codex-plan-type":
			result.HasQuotaHeaders = true
			result.PlanType = strings.TrimSpace(value)
			continue
		case "x-codex-limit-name":
			result.HasQuotaHeaders = true
			continue
		}

		rest := strings.TrimPrefix(name, "x-codex-")
		family := ""
		sourceAndField := ""
		if strings.HasPrefix(rest, "primary-") || strings.HasPrefix(rest, "secondary-") {
			sourceAndField = rest
		} else if idx := strings.Index(rest, "-primary-"); idx > 0 {
			family = rest[:idx]
			sourceAndField = rest[idx+1:]
		} else if idx := strings.Index(rest, "-secondary-"); idx > 0 {
			family = rest[:idx]
			sourceAndField = rest[idx+1:]
		} else {
			continue
		}

		var source, field string
		switch {
		case strings.HasPrefix(sourceAndField, "primary-"):
			source = "primary"
			field = strings.TrimPrefix(sourceAndField, "primary-")
		case strings.HasPrefix(sourceAndField, "secondary-"):
			source = "secondary"
			field = strings.TrimPrefix(sourceAndField, "secondary-")
		default:
			continue
		}

		switch field {
		case "used-percent", "window-minutes", "reset-at", "reset-after-seconds":
		default:
			continue
		}

		window := ensureWindow(family, source)
		result.HasQuotaHeaders = true
		switch field {
		case "used-percent":
			if parsed, ok := parseFiniteFloat(value); ok && parsed >= 0 && parsed <= 100 {
				window.UsedPercent = &parsed
			}
		case "window-minutes":
			if parsed, ok := parseNonNegativeInt(value); ok {
				window.WindowMinutes = parsed
			}
		case "reset-at":
			if parsed, ok := parsePositiveUnix(value); ok {
				window.ResetAtUnix = parsed
				window.ResetAt = time.Unix(parsed, 0).UTC()
			}
		case "reset-after-seconds":
			if parsed, ok := parseNonNegativeInt(value); ok && parsed <= maxQuotaResetAfterSeconds {
				window.ResetAfterSeconds = parsed
			}
		}
	}

	finalize := func(key string) {
		window := windowsByKey[key]
		if window == nil {
			return
		}
		window.Valid = window.WindowMinutes > 0 && (window.ResetAtUnix > 0 || window.ResetAfterSeconds > 0)
	}
	for _, key := range baseOrder {
		finalize(key)
		if w := windowsByKey[key]; w != nil && w.Valid {
			result.BaseWindows = append(result.BaseWindows, *w)
		}
	}
	for _, key := range namedOrder {
		finalize(key)
		if w := windowsByKey[key]; w != nil && w.Valid {
			family := w.Family
			result.NamedFamilies[family] = append(result.NamedFamilies[family], *w)
		}
	}
	for _, windows := range result.NamedFamilies {
		sort.Slice(windows, func(i, j int) bool {
			if windows[i].Source != windows[j].Source {
				return windows[i].Source == "primary"
			}
			return windows[i].ResetAtUnix < windows[j].ResetAtUnix
		})
	}

	result.ModelScoped, result.ModelScopedLimit = classifyActiveLimit(result.ActiveLimit, observedFamilies)
	if !result.ModelScoped {
		result.AccountFiveHour = selectFiveHourWindow(result.BaseWindows)
	}
	return result
}

func selectFiveHourWindow(windows []quotaWindow) *quotaWindow {
	var primary, secondary *quotaWindow
	for i := range windows {
		window := windows[i]
		if !window.Valid || window.WindowMinutes != fiveHourWindowMinutes {
			continue
		}
		switch window.Source {
		case "primary":
			if primary == nil {
				copyWindow := window
				primary = &copyWindow
			}
		case "secondary":
			if secondary == nil {
				copyWindow := window
				secondary = &copyWindow
			}
		}
	}
	if primary != nil {
		return primary
	}
	return secondary
}

func classifyActiveLimit(activeLimit string, observedFamilies map[string]struct{}) (bool, string) {
	active := normalizeLimitIdentifier(activeLimit)
	if active == "" {
		return false, ""
	}
	activeVariants := []string{active}
	if trimmed := strings.TrimPrefix(active, "codex-"); trimmed != active && trimmed != "" {
		activeVariants = append(activeVariants, trimmed)
	}
	for _, variant := range activeVariants {
		if variant == sharedAccountActiveLimit {
			return false, ""
		}
	}
	familyNames := make([]string, 0, len(observedFamilies))
	for family := range observedFamilies {
		familyNames = append(familyNames, family)
	}
	sort.Strings(familyNames)
	for _, family := range familyNames {
		normalizedFamily := normalizeLimitIdentifier(family)
		if normalizedFamily == "" {
			continue
		}
		for _, variant := range activeVariants {
			if variant == normalizedFamily || variant == "codex-"+normalizedFamily {
				return true, family
			}
		}
	}
	// Any active limit other than the shared account limit is treated as
	// model-scoped even when the upstream omitted matching named-family headers.
	return true, ""
}

func normalizeLimitIdentifier(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	raw = strings.ReplaceAll(raw, "_", "-")
	var builder strings.Builder
	lastDash := false
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.':
			builder.WriteRune(r)
			lastDash = false
		case r == '-' || r == ' ':
			if !lastDash {
				builder.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(builder.String(), "-")
}

func parseFiniteFloat(raw string) (float64, bool) {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return value, true
}

func parseNonNegativeInt(raw string) (int, bool) {
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || value < 0 || value > math.MaxInt {
		return 0, false
	}
	return int(value), true
}

func parsePositiveUnix(raw string) (int64, bool) {
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || value <= 0 {
		return 0, false
	}
	// Accept millisecond timestamps defensively if an upstream starts emitting them.
	if value > 1_000_000_000_000 {
		value /= 1000
	}
	if value <= 0 || value > maxQuotaResetAtUnix {
		return 0, false
	}
	return value, true
}

func durationFromSeconds(seconds int) (time.Duration, bool) {
	if seconds <= 0 || seconds > maxQuotaResetAfterSeconds || int64(seconds) > math.MaxInt64/int64(time.Second) {
		return 0, false
	}
	return time.Duration(seconds) * time.Second, true
}

// nextRunFromWindow computes the next firing time from a reported 5-hour window.
// Absolute reset_at and relative reset_after_seconds are both considered; the
// later estimate is used so clock skew or response latency never fires early.
func nextRunFromWindow(now time.Time, window quotaWindow, fireDelay time.Duration) (time.Time, bool) {
	now = now.UTC()
	candidate := time.Time{}
	if window.ResetAtUnix > 0 {
		candidate = time.Unix(window.ResetAtUnix, 0).UTC()
	}
	if duration, ok := durationFromSeconds(window.ResetAfterSeconds); ok {
		relative := now.Add(duration)
		if candidate.IsZero() || relative.After(candidate) {
			candidate = relative
		}
	}
	if candidate.IsZero() {
		return time.Time{}, false
	}
	if !candidate.After(now) {
		// A past reset on a successful response means the snapshot is stale or
		// the response landed exactly on a boundary. Wait one full 5-hour window
		// instead of spinning on a duplicate warmup.
		candidate = now.Add(fiveHourWindowDuration)
	}
	next := candidate.Add(fireDelay).UTC()
	if next.Year() < 0 || next.Year() > 9999 {
		return time.Time{}, false
	}
	return next, true
}
