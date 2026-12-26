package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var (
	errServiceStopped  = errors.New("warmup service is stopped")
	errAuthNotFound    = errors.New("codex auth was not found")
	errAuthNotEligible = errors.New("codex auth is not eligible for warmup")
	errAuthInFlight    = errors.New("codex auth warmup is already in flight")
	errAuthLeased      = errors.New("codex auth has an active persisted lease")
	errAuthNotDue      = errors.New("codex auth warmup is not due")
	errAuthParked      = errors.New("codex auth warmup is parked")
)

type pendingStateUpdate struct {
	description string
	apply       func(*stateFile) error
}

type warmupService struct {
	transport hostTransport
	cfg       Config
	store     *stateStore
	now       func() time.Time

	mu                 sync.Mutex
	started            bool
	stopping           bool
	stopCh             chan struct{}
	wakeCh             chan struct{}
	doneCh             chan struct{}
	inFlight           map[string]struct{}
	pendingState       map[string]pendingStateUpdate
	wg                 sync.WaitGroup
	lastReconcileAt    time.Time
	lastReconcileError string
	lastStateError     string
}

func newWarmupService(transport hostTransport, cfg Config, store *stateStore, now func() time.Time) *warmupService {
	if now == nil {
		now = time.Now
	}
	return &warmupService{
		transport:    transport,
		cfg:          cfg,
		store:        store,
		now:          now,
		stopCh:       make(chan struct{}),
		wakeCh:       make(chan struct{}, 1),
		inFlight:     make(map[string]struct{}),
		pendingState: make(map[string]pendingStateUpdate),
	}
}

func (s *warmupService) start() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.started || s.stopping {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.doneCh = make(chan struct{})
	done := s.doneCh
	s.mu.Unlock()
	go func() {
		defer close(done)
		s.loop()
	}()
}

func (s *warmupService) beginStop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.stopping {
		s.stopping = true
		close(s.stopCh)
	}
	s.mu.Unlock()
}

func (s *warmupService) waitStop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	started := s.started
	done := s.doneCh
	s.mu.Unlock()
	if started && done != nil {
		<-done
	}
	s.wg.Wait()
}

func (s *warmupService) stop() {
	s.beginStop()
	s.waitStop()
}

func (s *warmupService) isStopping() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopping
}

func (s *warmupService) wake() {
	if s == nil {
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *warmupService) loop() {
	nextReconcile := s.now().UTC().Add(time.Duration(s.cfg.QuietStartupDelay) * time.Millisecond)
	ready := !s.now().UTC().Before(nextReconcile)
	for {
		now := s.now().UTC()
		if !ready {
			wait := nextReconcile.Sub(now)
			if wait < 0 {
				wait = 0
			}
			timer := time.NewTimer(wait)
			select {
			case <-s.stopCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			case <-s.wakeCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				ready = true
				nextReconcile = s.now().UTC()
			case <-timer.C:
				ready = true
			}
			continue
		}
		if !now.Before(nextReconcile) {
			_ = s.reconcile(now)
			now = s.now().UTC()
			nextReconcile = now.Add(time.Duration(s.cfg.ReconcileSeconds) * time.Second)
		}
		pendingErr := s.retryPendingState()
		var dispatchErr error
		if pendingErr == nil {
			dispatchErr = s.dispatchDue(now)
		}
		stateErr := pendingErr
		if dispatchErr != nil {
			stateErr = dispatchErr
		}
		wait := nextReconcile.Sub(now)
		if wait < 0 {
			wait = 0
		}
		if stateErr != nil {
			retryWait := time.Duration(s.cfg.RetryBaseSeconds) * time.Second
			if retryWait <= 0 {
				retryWait = time.Second
			}
			if wait == 0 || retryWait < wait {
				wait = retryWait
			}
		} else if wakeAt := s.nextWake(s.store.Snapshot(), now); !wakeAt.IsZero() {
			delta := wakeAt.Sub(now)
			if delta <= 0 {
				wait = 0
			} else if delta < wait {
				wait = delta
			}
		}
		if wait < time.Millisecond {
			wait = time.Millisecond
		}
		timer := time.NewTimer(wait)
		select {
		case <-s.stopCh:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-s.wakeCh:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			nextReconcile = s.now().UTC()
		case <-timer.C:
		}
	}
}

func (s *warmupService) reconcile(now time.Time) error {
	now = now.UTC()
	entries, err := s.transport.AuthList()
	if err != nil {
		s.mu.Lock()
		s.lastReconcileAt = now
		s.lastReconcileError = truncateMessage(err.Error(), maxWarmupErrorMessageSize)
		s.mu.Unlock()
		return err
	}
	persisted, err := s.store.UpdateIfChanged(func(sf *stateFile) (bool, error) {

		seen := make(map[string]struct{}, len(entries))
		changed := false
		for _, entry := range entries {
			key := authKey(entry)
			if key == "" || !isCodexAuth(entry) {
				continue
			}
			seen[key] = struct{}{}
			existing := sf.Auths[key]
			old := cloneAuthState(existing)
			if existing == nil {
				existing = &authState{AuthID: key, FirstSeenAt: now}
				sf.Auths[key] = existing
			}
			existing.AuthIndex = strings.TrimSpace(entry.AuthIndex)
			existing.Name = strings.TrimSpace(entry.Name)
			existing.Label = strings.TrimSpace(entry.Label)
			existing.Email = strings.TrimSpace(entry.Email)
			existing.Provider = codexProviderLabel(entry)
			existing.Status = strings.TrimSpace(entry.Status)
			existing.Disabled = entry.Disabled
			existing.Unavailable = entry.Unavailable
			existing.Present = true
			existing.LastSeenAt = now
			existing.Eligible = isEligibleCodex(entry)
			if existing.Eligible && !existing.Parked && existing.NextRunAt.IsZero() {
				existing.NextRunAt = now
			}
			if old == nil {
				changed = true
				continue
			}
			old.LastSeenAt = existing.LastSeenAt
			if !reflect.DeepEqual(old, existing) {
				changed = true
			}
		}
		for id, item := range sf.Auths {
			if item == nil {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			if !isTrackedStoredAuth(item) {
				delete(sf.Auths, id)
				changed = true
				continue
			}
			if item.Present || item.Eligible {
				item.Present = false
				item.Eligible = false
				changed = true
			}
		}
		return changed, nil
	})
	if err != nil {
		s.mu.Lock()
		s.lastReconcileAt = now
		s.lastReconcileError = truncateMessage(err.Error(), maxWarmupErrorMessageSize)
		s.lastStateError = s.lastReconcileError
		s.mu.Unlock()
		return err
	}
	s.mu.Lock()
	s.lastReconcileAt = now
	s.lastReconcileError = ""
	if persisted {
		s.lastStateError = ""
	}
	s.mu.Unlock()
	return nil
}

func (s *warmupService) dispatchDue(now time.Time) error {
	if s == nil || s.transport == nil {
		return nil
	}
	now = now.UTC()
	snap := s.store.Snapshot()
	ids := make([]string, 0)
	for id, item := range snap.Auths {
		if item == nil || !item.Present || !item.Eligible || item.Parked {
			continue
		}
		if !item.NextRunAt.IsZero() && item.NextRunAt.After(now) {
			continue
		}
		if item.LeaseUntil.After(now) {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if _, err := s.tryLaunch(id, "schedule", now); err != nil {
			if isClaimSkipError(err) {
				continue
			}
			wrapped := fmt.Errorf("persist warmup claim for %s: %w", id, err)
			s.recordStateError(wrapped)
			return wrapped
		}
	}
	return nil
}

func isClaimSkipError(err error) bool {
	return errors.Is(err, errAuthNotFound) ||
		errors.Is(err, errAuthNotEligible) ||
		errors.Is(err, errAuthParked) ||
		errors.Is(err, errAuthLeased) ||
		errors.Is(err, errAuthNotDue) ||
		errors.Is(err, errAuthInFlight) ||
		errors.Is(err, errServiceStopped)
}

func (s *warmupService) tryLaunch(authID, source string, now time.Time) (bool, error) {
	if err := s.claim(authID, source, now, true); err != nil {
		return false, err
	}
	go func() {
		defer s.wake()
		defer s.release(authID, true)
		s.execute(authID, source, now)
	}()
	return true, nil
}

func (s *warmupService) claim(authID, source string, now time.Time, async bool) error {
	if s == nil || s.store == nil || s.transport == nil {
		return errServiceStopped
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return errAuthNotFound
	}
	now = now.UTC()
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return errServiceStopped
	}
	if _, busy := s.inFlight[authID]; busy {
		s.mu.Unlock()
		return errAuthInFlight
	}
	s.inFlight[authID] = struct{}{}
	if async {
		s.wg.Add(1)
	}
	s.mu.Unlock()

	err := s.store.Update(func(sf *stateFile) error {
		item := sf.Auths[authID]
		if item == nil {
			return errAuthNotFound
		}
		if !item.Present || !item.Eligible {
			return errAuthNotEligible
		}
		if item.Parked {
			return errAuthParked
		}
		if item.LeaseUntil.After(now) {
			return errAuthLeased
		}
		if !item.NextRunAt.IsZero() && item.NextRunAt.After(now) {
			return errAuthNotDue
		}
		item.LeaseUntil = now.Add(time.Duration(s.cfg.LeaseSeconds) * time.Second)
		item.LastAttemptAt = now
		item.LastAttemptSource = source
		return nil
	})
	if err != nil {
		s.mu.Lock()
		delete(s.inFlight, authID)
		if async {
			s.wg.Done()
		}
		s.mu.Unlock()
		return err
	}
	s.clearStateError()
	return nil
}

func (s *warmupService) release(authID string, async bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.inFlight, authID)
	if async {
		s.wg.Done()
	}
}

// runOnce executes one claimed warmup synchronously. It is used by tests and
// shares the same claim/lease/execute path as scheduled runs.
func (s *warmupService) runOnce(authID, source string, now time.Time) error {
	if err := s.claim(authID, source, now, false); err != nil {
		return err
	}
	defer s.wake()
	defer s.release(authID, false)
	s.execute(authID, source, now)
	return nil
}

type warmupRequestBody struct {
	Model           string `json:"model"`
	Input           string `json:"input"`
	MaxOutputTokens int    `json:"max_output_tokens"`
}

func (s *warmupService) execute(authID, source string, startedAt time.Time) {
	if s.isStopping() {
		s.recordInterrupted(authID, source, startedAt.UTC(), 0)
		return
	}
	body, errMarshal := json.Marshal(warmupRequestBody{
		Model:           s.cfg.Model,
		Input:           s.cfg.Prompt,
		MaxOutputTokens: s.cfg.MaxOutputTokens,
	})
	if errMarshal != nil {
		s.recordFailure(authID, source, startedAt, 0, errMarshal, 0)
		return
	}
	req := pluginapi.HostModelExecutionRequest{
		EntryProtocol:  entryProtocolResponses,
		ExitProtocol:   exitProtocolResponses,
		Model:          s.cfg.Model,
		Stream:         false,
		Body:           body,
		Headers:        http.Header{},
		Query:          map[string][]string{},
		ForcedProvider: "codex",
		AuthID:         authID,
	}
	start := s.now()
	resp, errCall := s.transport.ExecuteModel(req)
	end := s.now()
	if end.Before(start) {
		end = start
	}
	durationMs := end.Sub(start).Milliseconds()
	completedAt := end.UTC()
	if errCall != nil {
		if s.isStopping() {
			s.recordInterrupted(authID, source, completedAt, durationMs)
			return
		}
		status, message := classifyHostError(errCall)
		s.recordFailure(authID, source, completedAt, status, errors.New(message), durationMs)
		return
	}
	statusCode := resp.StatusCode
	if statusCode < 200 || statusCode >= 300 {
		if s.isStopping() {
			s.recordInterrupted(authID, source, completedAt, durationMs)
			return
		}
		s.recordFailure(authID, source, completedAt, statusCode, fmt.Errorf("upstream returned status %d", statusCode), durationMs)
		return
	}
	result := parseCodexQuotaHeaders(resp.Headers)
	fireDelay := time.Duration(s.cfg.FireDelaySeconds) * time.Second
	nowUTC := completedAt
	applyResult := func(sf *stateFile) error {
		item := sf.Auths[authID]
		if item == nil {
			return errAuthNotFound
		}
		item.LeaseUntil = time.Time{}
		item.LastAttemptAt = nowUTC
		item.LastAttemptSource = source
		item.LastStatusCode = statusCode
		item.LastDurationMs = durationMs
		item.LastSuccessAt = nowUTC
		item.LastError = ""
		item.LastErrorAt = time.Time{}
		item.ConsecutiveFailures = 0
		item.LastWarning = ""

		switch {
		case result.ModelScoped:
			reason := modelScopedParkReason(result)
			item.Parked = true
			item.ParkCode = "model_scoped_limit"
			item.ParkReason = reason
			item.LastWarning = reason
			item.NextRunAt = time.Time{}
			item.Quota = &quotaRecord{
				WindowSource:       "model_scoped",
				ActiveLimit:        result.ActiveLimit,
				PlanType:           result.PlanType,
				OtherWindowSummary: describeQuotaWindows(result),
			}
		case result.AccountFiveHour != nil:
			window := *result.AccountFiveHour
			nextRun, ok := nextRunFromWindow(nowUTC, window, fireDelay)
			if !ok {
				reason := "Codex response did not include usable 5-hour reset timing; warmup parked."
				item.Parked = true
				item.ParkCode = "no_five_hour_window"
				item.ParkReason = reason
				item.LastWarning = reason
				item.NextRunAt = time.Time{}
				item.Quota = &quotaRecord{
					WindowSource:       "unavailable",
					ActiveLimit:        result.ActiveLimit,
					PlanType:           result.PlanType,
					OtherWindowSummary: describeQuotaWindows(result),
				}
				return nil
			}
			item.Parked = false
			item.ParkCode = ""
			item.ParkReason = ""
			item.LastWarning = ""
			item.NextRunAt = nextRun
			item.Quota = buildQuotaRecord(result, window, nextRun.Add(-fireDelay), nowUTC)
		default:
			code := "quota_headers_missing"
			reason := "Codex response did not include X-Codex quota headers; warmup parked to avoid polling on an unknown schedule."
			if result.HasQuotaHeaders {
				code = "no_five_hour_window"
				reason = "Codex response did not include a valid 300-minute account quota window; warmup parked to avoid polling on an unknown schedule."
			}
			item.Parked = true
			item.ParkCode = code
			item.ParkReason = reason
			item.LastWarning = reason
			item.NextRunAt = time.Time{}
			item.Quota = &quotaRecord{
				WindowSource:       "unavailable",
				ActiveLimit:        result.ActiveLimit,
				PlanType:           result.PlanType,
				OtherWindowSummary: describeQuotaWindows(result),
			}
		}
		return nil
	}
	s.commitStateUpdate(authID, "persist warmup result", applyResult)
}

func (s *warmupService) recordFailure(authID, source string, at time.Time, status int, cause error, durationMs int64) {
	at = at.UTC()
	message := truncateMessage(cause.Error(), maxWarmupErrorMessageSize)
	applyFailure := func(sf *stateFile) error {
		item := sf.Auths[authID]
		if item == nil {
			return errAuthNotFound
		}
		item.LeaseUntil = time.Time{}
		item.LastAttemptAt = at
		item.LastAttemptSource = source
		item.LastStatusCode = status
		item.LastDurationMs = durationMs
		item.LastError = message
		item.LastErrorAt = at
		item.ConsecutiveFailures++
		backoff := retryBackoff(item.ConsecutiveFailures,
			time.Duration(s.cfg.RetryBaseSeconds)*time.Second,
			time.Duration(s.cfg.RetryMaxSeconds)*time.Second)
		item.NextRunAt = at.Add(backoff)
		return nil
	}
	s.commitStateUpdate(authID, "persist warmup failure", applyFailure)
}

func (s *warmupService) recordInterrupted(authID, source string, at time.Time, durationMs int64) {
	at = at.UTC()
	applyInterrupted := func(sf *stateFile) error {
		item := sf.Auths[authID]
		if item == nil {
			return errAuthNotFound
		}
		item.LeaseUntil = time.Time{}
		item.LastAttemptAt = at
		item.LastAttemptSource = source
		item.LastDurationMs = durationMs
		return nil
	}
	s.commitStateUpdate(authID, "persist interrupted warmup", applyInterrupted)
}

func (s *warmupService) commitStateUpdate(authID, description string, apply func(*stateFile) error) {
	err := s.store.Update(apply)
	if err != nil {
		if !errors.Is(err, errAuthNotFound) {
			s.queuePendingStateUpdate(authID, description, apply)
		}
		s.recordStateError(fmt.Errorf("%s for %s: %w", description, authID, err))
		return
	}
	s.removePendingStateUpdate(authID)
	s.clearStateError()
}

func (s *warmupService) queuePendingStateUpdate(authID, description string, apply func(*stateFile) error) {
	if s == nil || apply == nil {
		return
	}
	s.mu.Lock()
	if s.pendingState == nil {
		s.pendingState = make(map[string]pendingStateUpdate)
	}
	s.pendingState[authID] = pendingStateUpdate{description: description, apply: apply}
	s.mu.Unlock()
}

func (s *warmupService) removePendingStateUpdate(authID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.pendingState, authID)
	s.mu.Unlock()
}

func (s *warmupService) retryPendingState() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if len(s.pendingState) == 0 {
		s.mu.Unlock()
		return nil
	}
	type pendingItem struct {
		authID string
		update pendingStateUpdate
	}
	items := make([]pendingItem, 0, len(s.pendingState))
	for authID, update := range s.pendingState {
		items = append(items, pendingItem{authID: authID, update: update})
	}
	s.mu.Unlock()
	sort.Slice(items, func(i, j int) bool { return items[i].authID < items[j].authID })
	for _, item := range items {
		if err := s.store.Update(item.update.apply); err != nil {
			if errors.Is(err, errAuthNotFound) {
				s.removePendingStateUpdate(item.authID)
				continue
			}
			wrapped := fmt.Errorf("%s for %s: %w", item.update.description, item.authID, err)
			s.recordStateError(wrapped)
			return wrapped
		}
		s.removePendingStateUpdate(item.authID)
	}
	s.clearStateError()
	return nil
}

func (s *warmupService) recordStateError(err error) {
	if s == nil || err == nil {
		return
	}
	s.mu.Lock()
	s.lastStateError = truncateMessage(err.Error(), maxWarmupErrorMessageSize)
	s.mu.Unlock()
}

func (s *warmupService) clearStateError() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.lastStateError = ""
	s.mu.Unlock()
}

func classifyHostError(err error) (int, string) {
	if err == nil {
		return 0, ""
	}
	status := 0
	var perr *pluginabi.Error
	if errors.As(err, &perr) && perr != nil {
		status = perr.HTTPStatus
	}
	message := strings.TrimSpace(err.Error())
	if message == "" {
		message = "warmup request failed"
	}
	return status, truncateMessage(message, maxWarmupErrorMessageSize)
}

func retryBackoff(attempt int, base, max time.Duration) time.Duration {
	if base <= 0 {
		base = time.Second
	}
	if max < base {
		max = base
	}
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 32 {
		return max
	}
	d := base
	for i := 1; i < attempt; i++ {
		if d >= max/2 {
			return max
		}
		d *= 2
	}
	if d > max {
		return max
	}
	return d
}

func truncateMessage(raw string, limit int) string {
	raw = strings.TrimSpace(raw)
	if limit <= 0 || len(raw) <= limit {
		return raw
	}
	suffix := ""
	budget := limit
	if limit > 3 {
		suffix = "..."
		budget = limit - 3
	}
	cut := budget
	for cut > 0 && cut < len(raw) && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	if cut < 0 {
		cut = 0
	}
	return raw[:cut] + suffix
}

func authKey(entry pluginapi.HostAuthFileEntry) string {
	return strings.TrimSpace(entry.ID)
}

func codexProviderLabel(entry pluginapi.HostAuthFileEntry) string {
	if isCodexAuth(entry) {
		return "codex"
	}
	if p := strings.TrimSpace(entry.Provider); p != "" {
		return p
	}
	return strings.TrimSpace(entry.Type)
}

func isCodexAuth(entry pluginapi.HostAuthFileEntry) bool {
	return strings.EqualFold(strings.TrimSpace(entry.Provider), "codex") ||
		strings.EqualFold(strings.TrimSpace(entry.Type), "codex")
}

func isTrackedStoredAuth(item *authState) bool {
	if item == nil {
		return false
	}
	id := strings.TrimSpace(item.AuthID)
	if id == "" || strings.HasPrefix(id, "name:") || strings.HasPrefix(id, "auth_index:") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(item.Provider), "codex")
}

func isEligibleCodex(entry pluginapi.HostAuthFileEntry) bool {
	if strings.TrimSpace(entry.ID) == "" {
		return false
	}
	if entry.Disabled || strings.EqualFold(strings.TrimSpace(entry.Status), "disabled") {
		return false
	}
	return isCodexAuth(entry)
}

func modelScopedParkReason(result quotaParseResult) string {
	limit := strings.TrimSpace(result.ActiveLimit)
	if limit == "" {
		limit = "unknown"
	}
	family := strings.TrimSpace(result.ModelScopedLimit)
	if family != "" {
		return fmt.Sprintf("model-scoped Codex quota limit %q (family %q) is active; base X-Codex-Primary/Secondary-* headers describe that model bucket instead of the shared account 5-hour window. Warmup parked; use a shared-quota model or probe manually.", limit, family)
	}
	return fmt.Sprintf("model-scoped Codex quota limit %q is active; base X-Codex-Primary/Secondary-* headers do not describe the shared account 5-hour window. Warmup parked; use a shared-quota model or probe manually.", limit)
}

func describeQuotaWindows(result quotaParseResult) string {
	parts := make([]string, 0, len(result.BaseWindows)+len(result.NamedFamilies))
	for _, w := range result.BaseWindows {
		parts = append(parts, describeWindow(w))
	}
	families := make([]string, 0, len(result.NamedFamilies))
	for family := range result.NamedFamilies {
		families = append(families, family)
	}
	sort.Strings(families)
	for _, family := range families {
		for _, w := range result.NamedFamilies[family] {
			label := family + ":" + w.Source
			parts = append(parts, fmt.Sprintf("%s window_minutes=%d reset_at=%s reset_after_seconds=%d", label, w.WindowMinutes, formatWindowReset(w), w.ResetAfterSeconds))
		}
	}
	return truncateMessage(strings.Join(parts, "; "), 1024)
}

func describeWindow(w quotaWindow) string {
	return fmt.Sprintf("%s window_minutes=%d used_percent=%s reset_at=%s reset_after_seconds=%d", w.Source, w.WindowMinutes, formatPercent(w.UsedPercent), formatWindowReset(w), w.ResetAfterSeconds)
}

func formatPercent(v *float64) string {
	if v == nil {
		return "unknown"
	}
	return fmt.Sprintf("%g", *v)
}

func formatWindowReset(w quotaWindow) string {
	if w.ResetAtUnix > 0 {
		return time.Unix(w.ResetAtUnix, 0).UTC().Format(time.RFC3339)
	}
	return ""
}

func buildQuotaRecord(result quotaParseResult, selected quotaWindow, resetAt, observedAt time.Time) *quotaRecord {
	record := &quotaRecord{
		WindowSource:      "headers_" + selected.Source,
		WindowLabel:       selected.Source,
		WindowMinutes:     selected.WindowMinutes,
		UsedPercent:       cloneFloat(selected.UsedPercent),
		ResetAt:           resetAt.UTC(),
		ResetAfterSeconds: selected.ResetAfterSeconds,
		ActiveLimit:       result.ActiveLimit,
		PlanType:          result.PlanType,
	}
	for _, w := range result.BaseWindows {
		if w.Source == selected.Source {
			continue
		}
		if w.Source == "secondary" {
			record.SecondaryMinutes = w.WindowMinutes
			record.SecondaryResetAt = windowResetEstimate(observedAt, w)
			record.SecondaryUsedPct = cloneFloat(w.UsedPercent)
		}
	}
	others := make([]string, 0, len(result.BaseWindows)-1)
	for _, w := range result.BaseWindows {
		if w.Source != selected.Source {
			others = append(others, describeWindow(w))
		}
	}
	record.OtherWindowSummary = truncateMessage(strings.Join(others, "; "), 1024)
	return record
}

func windowResetEstimate(fallbackNow time.Time, w quotaWindow) time.Time {
	if w.ResetAtUnix > 0 {
		return time.Unix(w.ResetAtUnix, 0).UTC()
	}
	if duration, ok := durationFromSeconds(w.ResetAfterSeconds); ok {
		return fallbackNow.UTC().Add(duration)
	}
	return time.Time{}
}

func cloneFloat(v *float64) *float64 {
	if v == nil {
		return nil
	}
	copyValue := *v
	return &copyValue
}

func (s *warmupService) nextWake(snapshot stateFile, now time.Time) time.Time {
	if s == nil {
		return time.Time{}
	}
	now = now.UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	var earliest time.Time
	consider := func(t time.Time) {
		if t.IsZero() || !t.After(now) {
			return
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	for id, item := range snapshot.Auths {
		if item == nil || !item.Present || !item.Eligible || item.Parked {
			continue
		}
		if _, busy := s.inFlight[id]; busy {
			continue
		}
		if item.NextRunAt.IsZero() || !item.NextRunAt.After(now) {
			if item.LeaseUntil.After(now) {
				consider(item.LeaseUntil)
				continue
			}
			return now
		}
		consider(item.NextRunAt)
		if item.LeaseUntil.After(now) {
			consider(item.LeaseUntil)
		}
	}
	return earliest
}

type triggerSkip struct {
	AuthID string `json:"auth_id"`
	Reason string `json:"reason"`
}

type triggerResult struct {
	Accepted []string      `json:"accepted_auth_ids"`
	Skipped  []triggerSkip `json:"skipped,omitempty"`
}

// Trigger clears parking/scheduled timing for one eligible auth or all eligible
// auths and wakes the scheduler. It never bypasses an active lease.
func (s *warmupService) Trigger(authID string, now time.Time) (triggerResult, error) {
	if s == nil || s.store == nil {
		return triggerResult{}, errServiceStopped
	}
	authID = strings.TrimSpace(authID)
	now = now.UTC()
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return triggerResult{}, errServiceStopped
	}
	busy := make(map[string]struct{}, len(s.inFlight))
	for id := range s.inFlight {
		busy[id] = struct{}{}
	}
	s.mu.Unlock()

	result := triggerResult{Accepted: make([]string, 0)}
	err := s.store.Update(func(sf *stateFile) error {
		if authID != "" {
			item := sf.Auths[authID]
			if item == nil {
				return errAuthNotFound
			}
			if !item.Present || !item.Eligible {
				return errAuthNotEligible
			}
			if _, ok := busy[authID]; ok {
				return errAuthInFlight
			}
			if item.LeaseUntil.After(now) {
				return errAuthLeased
			}
			resetForManualProbe(item, now)
			result.Accepted = append(result.Accepted, authID)
			return nil
		}
		ids := make([]string, 0, len(sf.Auths))
		for id := range sf.Auths {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			item := sf.Auths[id]
			if item == nil || !item.Present || !item.Eligible {
				continue
			}
			if _, ok := busy[id]; ok {
				result.Skipped = append(result.Skipped, triggerSkip{AuthID: id, Reason: "in_flight"})
				continue
			}
			if item.LeaseUntil.After(now) {
				result.Skipped = append(result.Skipped, triggerSkip{AuthID: id, Reason: "leased"})
				continue
			}
			resetForManualProbe(item, now)
			result.Accepted = append(result.Accepted, id)
		}
		return nil
	})
	if err != nil {
		return triggerResult{}, err
	}
	s.wake()
	return result, nil
}

func resetForManualProbe(item *authState, now time.Time) {
	item.Parked = false
	item.ParkCode = ""
	item.ParkReason = ""
	item.LastWarning = ""
	item.NextRunAt = now.UTC()
}

func (s *warmupService) status() serviceStatus {
	if s == nil {
		return serviceStatus{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	inFlight := make([]string, 0, len(s.inFlight))
	for id := range s.inFlight {
		inFlight = append(inFlight, id)
	}
	sort.Strings(inFlight)
	return serviceStatus{
		Started:            s.started,
		Stopped:            s.stopping,
		LastReconcileAt:    s.lastReconcileAt,
		LastReconcileError: s.lastReconcileError,
		LastStateError:     s.lastStateError,
		InFlight:           inFlight,
	}
}

type serviceStatus struct {
	Started            bool      `json:"started"`
	Stopped            bool      `json:"stopped"`
	LastReconcileAt    time.Time `json:"last_reconcile_at,omitzero"`
	LastReconcileError string    `json:"last_reconcile_error,omitempty"`
	LastStateError     string    `json:"last_state_error,omitempty"`
	InFlight           []string  `json:"in_flight,omitempty"`
}
