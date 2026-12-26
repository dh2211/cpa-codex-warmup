package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fakeTransport struct {
	mu          sync.Mutex
	auths       []pluginapi.HostAuthFileEntry
	listErr     error
	listCalls   int
	calls       []pluginapi.HostModelExecutionRequest
	respond     func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error)
	execStarted chan pluginapi.HostModelExecutionRequest
	release     chan struct{}
}

func (f *fakeTransport) AuthList() ([]pluginapi.HostAuthFileEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]pluginapi.HostAuthFileEntry(nil), f.auths...), nil
}

func (f *fakeTransport) ExecuteModel(req pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	respond := f.respond
	started := f.execStarted
	release := f.release
	f.mu.Unlock()
	if started != nil {
		select {
		case started <- req:
		default:
		}
	}
	if release != nil {
		<-release
	}
	if respond != nil {
		return respond(req)
	}
	return normalWarmupResponse(time.Now(), 12.5), nil
}

func (f *fakeTransport) setAuths(auths ...pluginapi.HostAuthFileEntry) {
	f.mu.Lock()
	f.auths = append([]pluginapi.HostAuthFileEntry(nil), auths...)
	f.mu.Unlock()
}

func (f *fakeTransport) setRespond(fn func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error)) {
	f.mu.Lock()
	f.respond = fn
	f.mu.Unlock()
}

func (f *fakeTransport) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeTransport) lastCall() pluginapi.HostModelExecutionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return pluginapi.HostModelExecutionRequest{}
	}
	return f.calls[len(f.calls)-1]
}

func (f *fakeTransport) allCalls() []pluginapi.HostModelExecutionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pluginapi.HostModelExecutionRequest(nil), f.calls...)
}

func codexAuth(id string) pluginapi.HostAuthFileEntry {
	return pluginapi.HostAuthFileEntry{
		ID:        id,
		AuthIndex: "idx-" + id,
		Name:      id + ".json",
		Type:      "codex",
		Provider:  "codex",
		Status:    "active",
		Label:     "Label " + id,
		Email:     id + "@example.test",
	}
}

func normalWarmupResponse(now time.Time, used float64) pluginapi.HostModelExecutionResponse {
	resetAt := now.UTC().Add(time.Hour)
	secondaryReset := now.UTC().Add(7 * 24 * time.Hour)
	headers := http.Header{
		"X-Codex-Active-Limit":             {"premium"},
		"X-Codex-Plan-Type":                {"pro"},
		"X-Codex-Primary-Used-Percent":     {strconv.FormatFloat(used, 'f', -1, 64)},
		"X-Codex-Primary-Window-Minutes":   {"300"},
		"X-Codex-Primary-Reset-At":         {strconv.FormatInt(resetAt.Unix(), 10)},
		"X-Codex-Secondary-Used-Percent":   {"3"},
		"X-Codex-Secondary-Window-Minutes": {"10080"},
		"X-Codex-Secondary-Reset-At":       {strconv.FormatInt(secondaryReset.Unix(), 10)},
	}
	return pluginapi.HostModelExecutionResponse{StatusCode: http.StatusOK, Headers: headers, Body: []byte(`{"status":"completed"}`)}
}

func modelScopedResponse() pluginapi.HostModelExecutionResponse {
	resetAt := time.Now().UTC().Add(24 * time.Hour).Unix()
	return pluginapi.HostModelExecutionResponse{
		StatusCode: http.StatusOK,
		Headers: http.Header{
			"X-Codex-Active-Limit":                     {"codex_bengalfox"},
			"X-Codex-Plan-Type":                        {"pro"},
			"X-Codex-Primary-Used-Percent":             {"2"},
			"X-Codex-Primary-Window-Minutes":           {"10080"},
			"X-Codex-Primary-Reset-At":                 {strconv.FormatInt(resetAt, 10)},
			"X-Codex-Bengalfox-Primary-Used-Percent":   {"2"},
			"X-Codex-Bengalfox-Primary-Window-Minutes": {"10080"},
			"X-Codex-Bengalfox-Primary-Reset-At":       {strconv.FormatInt(resetAt, 10)},
		},
	}
}

func testConfigFor(t *testing.T) Config {
	t.Helper()
	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
	cfg.QuietStartupDelay = 0
	return cfg
}

func newTestService(t *testing.T, cfg Config, transport hostTransport, clock *fakeClock) (*warmupService, *stateStore) {
	t.Helper()
	store, err := openStateStore(cfg.StateFile, clock.Now)
	if err != nil {
		t.Fatalf("openStateStore() error = %v", err)
	}
	if _, err := store.ApplyProbeSignature(cfg.ProbeSignature(), clock.Now()); err != nil {
		t.Fatalf("ApplyProbeSignature() error = %v", err)
	}
	svc := newWarmupService(transport, cfg, store, clock.Now)
	return svc, store
}

func TestReconcileFiltersEligibleCodexAuths(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{}
	transport.setAuths(
		codexAuth("A"),
		func() pluginapi.HostAuthFileEntry {
			e := codexAuth("B")
			e.Disabled = true
			return e
		}(),
		pluginapi.HostAuthFileEntry{ID: "C", AuthIndex: "idx-C", Name: "c.json", Provider: "openai", Type: "openai", Status: "active"},
		func() pluginapi.HostAuthFileEntry {
			e := codexAuth("D")
			e.Status = "disabled"
			return e
		}(),
		func() pluginapi.HostAuthFileEntry {
			e := codexAuth("E")
			e.Status = "error"
			e.Unavailable = true
			return e
		}(),
		pluginapi.HostAuthFileEntry{Name: "no-id.json", Provider: "codex", Type: "codex", Status: "active"},
	)
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatalf("reconcile() error = %v", err)
	}
	snap := store.Snapshot()
	if a := snap.Auths["A"]; a == nil || !a.Present || !a.Eligible || !a.NextRunAt.Equal(now) {
		t.Fatalf("auth A = %+v, want present eligible due now", a)
	}
	if e := snap.Auths["E"]; e == nil || !e.Present || !e.Eligible || !e.Unavailable {
		t.Fatalf("auth E = %+v, want eligible unavailable", e)
	}
	for _, id := range []string{"B", "D"} {
		item := snap.Auths[id]
		if item == nil || item.Eligible {
			t.Fatalf("disabled codex auth %s = %+v, want tracked ineligible", id, item)
		}
	}
	for _, id := range []string{"C", "name:no-id.json", ""} {
		if item := snap.Auths[id]; item != nil {
			t.Fatalf("auth %s = %+v, want not tracked", id, item)
		}
	}

	transport.mu.Lock()
	transport.listErr = pluginabi.NewError("host_call_failed", "auth list unavailable")
	transport.mu.Unlock()
	if err := svc.reconcile(now.Add(time.Minute)); err == nil {
		t.Fatal("reconcile() error = nil, want list error")
	}
	status := svc.status()
	if !strings.Contains(status.LastReconcileError, "auth list unavailable") {
		t.Fatalf("LastReconcileError = %q", status.LastReconcileError)
	}
}

func TestPinnedWarmupAndFiveHourSchedule(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"))
	resetAt := now.Add(time.Hour)
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return normalWarmupResponse(now, 12.5), nil
	})
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatalf("reconcile() error = %v", err)
	}
	if err := svc.runOnce("A", "schedule", now); err != nil {
		t.Fatalf("runOnce() error = %v", err)
	}
	if transport.callCount() != 1 {
		t.Fatalf("callCount = %d, want 1", transport.callCount())
	}
	req := transport.lastCall()
	if req.AuthID != "A" || req.ForcedProvider != "codex" || req.Model != cfg.Model || req.Stream {
		t.Fatalf("request pinning/protocol wrong: %+v", req)
	}
	if req.EntryProtocol != entryProtocolResponses || req.ExitProtocol != exitProtocolResponses {
		t.Fatalf("protocols = %q/%q", req.EntryProtocol, req.ExitProtocol)
	}
	var body warmupRequestBody
	if err := json.Unmarshal(req.Body, &body); err != nil {
		t.Fatalf("request body is not warmup JSON: %v (%s)", err, req.Body)
	}
	if body.Model != cfg.Model || body.Input != cfg.Prompt || body.MaxOutputTokens != cfg.MaxOutputTokens {
		t.Fatalf("request body = %+v", body)
	}
	snap := store.Snapshot()
	item := snap.Auths["A"]
	if item == nil {
		t.Fatal("auth A missing")
	}
	if item.LeaseUntil != (time.Time{}) {
		t.Fatalf("LeaseUntil = %s, want cleared", item.LeaseUntil)
	}
	wantNext := resetAt.Add(time.Duration(cfg.FireDelaySeconds) * time.Second)
	if !item.NextRunAt.Equal(wantNext) {
		t.Fatalf("NextRunAt = %s, want %s", item.NextRunAt, wantNext)
	}
	if item.LastStatusCode != 200 || item.LastAttemptSource != "schedule" || !item.LastSuccessAt.Equal(now) || item.ConsecutiveFailures != 0 || item.LastError != "" {
		t.Fatalf("attempt history = %+v", item)
	}
	if item.Parked || item.ParkCode != "" || item.ParkReason != "" {
		t.Fatalf("unexpected park state: %+v", item)
	}
	q := item.Quota
	if q == nil || q.WindowSource != "headers_primary" || q.WindowMinutes != 300 || q.ActiveLimit != "premium" || q.PlanType != "pro" {
		t.Fatalf("quota = %+v", q)
	}
	if q.UsedPercent == nil || *q.UsedPercent != 12.5 || !q.ResetAt.Equal(resetAt) {
		t.Fatalf("quota reset/used = %+v", q)
	}
	if q.SecondaryMinutes != 10080 || q.SecondaryUsedPct == nil || *q.SecondaryUsedPct != 3 || !q.SecondaryResetAt.Equal(now.Add(7*24*time.Hour)) {
		t.Fatalf("secondary quota = %+v", q)
	}
}

func TestFailureBackoffAndRecovery(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	cfg.RetryBaseSeconds = 60
	cfg.RetryMaxSeconds = 1800
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"))
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return pluginapi.HostModelExecutionResponse{}, pluginabi.NewError("host_call_failed", "status 500: upstream boom", 500)
	})
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	if err := svc.runOnce("A", "schedule", now); err != nil {
		t.Fatalf("runOnce() error = %v", err)
	}
	item := store.Snapshot().Auths["A"]
	if item.ConsecutiveFailures != 1 || item.LastStatusCode != 500 || !strings.Contains(item.LastError, "upstream boom") {
		t.Fatalf("failure state = %+v", item)
	}
	if !item.NextRunAt.Equal(now.Add(60 * time.Second)) {
		t.Fatalf("first retry NextRunAt = %s, want %s", item.NextRunAt, now.Add(60*time.Second))
	}
	if !item.LeaseUntil.IsZero() || !item.LastSuccessAt.IsZero() {
		t.Fatalf("lease/success wrong after failure: %+v", item)
	}
	if err := svc.runOnce("A", "schedule", now); err != errAuthNotDue {
		t.Fatalf("runOnce before due = %v, want errAuthNotDue", err)
	}

	clock.Advance(60 * time.Second)
	now2 := clock.Now()
	if err := svc.runOnce("A", "schedule", now2); err != nil {
		t.Fatalf("runOnce(second) error = %v", err)
	}
	item = store.Snapshot().Auths["A"]
	if item.ConsecutiveFailures != 2 || !item.NextRunAt.Equal(now2.Add(120*time.Second)) {
		t.Fatalf("second failure state = %+v", item)
	}

	clock.Advance(120 * time.Second)
	now3 := clock.Now()
	transport.setRespond(func(req pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return normalWarmupResponse(now3, 30), nil
	})
	if err := svc.runOnce("A", "manual", now3); err != nil {
		t.Fatalf("runOnce(success) error = %v", err)
	}
	item = store.Snapshot().Auths["A"]
	if item.ConsecutiveFailures != 0 || item.LastError != "" || !item.LastErrorAt.IsZero() {
		t.Fatalf("success did not clear errors: %+v", item)
	}
	if item.LastStatusCode != 200 || !item.LastSuccessAt.Equal(now3) || item.LastAttemptSource != "manual" {
		t.Fatalf("success state = %+v", item)
	}
	wantNext := now3.Add(time.Hour + time.Duration(cfg.FireDelaySeconds)*time.Second)
	if !item.NextRunAt.Equal(wantNext) {
		t.Fatalf("success NextRunAt = %s, want %s", item.NextRunAt, wantNext)
	}
	if transport.callCount() != 3 {
		t.Fatalf("callCount = %d, want 3", transport.callCount())
	}
}

func TestPersistedLeaseBlocksDuplicateButExpires(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"))
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(sf *stateFile) error {
		sf.Auths["A"].LeaseUntil = now.Add(5 * time.Minute)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.runOnce("A", "schedule", now); err != errAuthLeased {
		t.Fatalf("runOnce(leased) = %v, want errAuthLeased", err)
	}
	if transport.callCount() != 0 {
		t.Fatalf("leased auth executed a request")
	}
	clock.Advance(5*time.Minute + time.Second)
	now2 := clock.Now()
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return normalWarmupResponse(now2, 1), nil
	})
	if err := svc.runOnce("A", "schedule", now2); err != nil {
		t.Fatalf("runOnce(after lease expiry) error = %v", err)
	}
	if transport.callCount() != 1 {
		t.Fatalf("callCount = %d, want 1", transport.callCount())
	}
	if !store.Snapshot().Auths["A"].LeaseUntil.IsZero() {
		t.Fatal("lease was not cleared after completion")
	}
}

func TestSingleflightPreventsConcurrentDuplicate(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{
		execStarted: make(chan pluginapi.HostModelExecutionRequest, 1),
		release:     make(chan struct{}),
	}
	transport.setAuths(codexAuth("A"))
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return normalWarmupResponse(now, 2), nil
	})
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- svc.runOnce("A", "schedule", now)
	}()
	select {
	case <-transport.execStarted:
	case <-time.After(time.Second):
		t.Fatal("first warmup did not start")
	}
	if err := svc.runOnce("A", "manual", now); err != errAuthInFlight {
		t.Fatalf("concurrent runOnce = %v, want errAuthInFlight", err)
	}
	close(transport.release)
	if err := <-done; err != nil {
		t.Fatalf("first runOnce error = %v", err)
	}
	if transport.callCount() != 1 {
		t.Fatalf("callCount = %d, want 1", transport.callCount())
	}
	if store.Snapshot().Auths["A"].LeaseUntil != (time.Time{}) {
		t.Fatal("lease not cleared after singleflight completion")
	}
}

func TestRestartPreservesStateAndSignatureChangeForcesProbe(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"))
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return normalWarmupResponse(now, 20), nil
	})
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	if err := svc.runOnce("A", "schedule", now); err != nil {
		t.Fatal(err)
	}
	scheduled := store.Snapshot().Auths["A"].NextRunAt
	if scheduled.IsZero() || !scheduled.After(now) {
		t.Fatalf("unexpected schedule %s", scheduled)
	}

	// Simulate a process restart with the same state file and config signature.
	reloaded, err := openStateStore(cfg.StateFile, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := reloaded.ApplyProbeSignature(cfg.ProbeSignature(), clock.Now()); err != nil || changed {
		t.Fatalf("same signature after restart = %v,%v", changed, err)
	}
	transport2 := &fakeTransport{}
	transport2.setAuths(codexAuth("A"))
	transport2.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return normalWarmupResponse(now.Add(10*time.Minute), 21), nil
	})
	svc2 := newWarmupService(transport2, cfg, reloaded, clock.Now)
	clock.Advance(10 * time.Minute)
	now2 := clock.Now()
	if err := svc2.reconcile(now2); err != nil {
		t.Fatal(err)
	}
	svc2.dispatchDue(now2)
	time.Sleep(20 * time.Millisecond)
	if transport2.callCount() != 0 {
		t.Fatalf("restart fired before persisted NextRunAt; calls=%d", transport2.callCount())
	}
	item := reloaded.Snapshot().Auths["A"]
	if !item.NextRunAt.Equal(scheduled) {
		t.Fatalf("NextRunAt changed on restart: %s != %s", item.NextRunAt, scheduled)
	}
	if !item.LastSuccessAt.Equal(now) {
		t.Fatalf("LastSuccessAt changed on restart: %s", item.LastSuccessAt)
	}

	// Changing the request shape resets schedules and forces a fresh probe while keeping history.
	newCfg := cfg
	newCfg.Model = "gpt-5.4"
	changed, err := reloaded.ApplyProbeSignature(newCfg.ProbeSignature(), now2)
	if err != nil || !changed {
		t.Fatalf("ApplyProbeSignature(new) = %v,%v", changed, err)
	}
	item = reloaded.Snapshot().Auths["A"]
	if !item.NextRunAt.IsZero() || item.Parked {
		t.Fatalf("signature change did not clear schedule: %+v", item)
	}
	if !item.LastSuccessAt.Equal(now) || item.FirstSeenAt.IsZero() {
		t.Fatalf("signature change lost history: %+v", item)
	}
	svc3 := newWarmupService(transport2, newCfg, reloaded, clock.Now)
	if err := svc3.reconcile(now2); err != nil {
		t.Fatal(err)
	}
	item = reloaded.Snapshot().Auths["A"]
	if !item.NextRunAt.Equal(now2) {
		t.Fatalf("fresh probe NextRunAt = %s, want %s", item.NextRunAt, now2)
	}
	if err := svc3.runOnce("A", "schedule", now2); err != nil {
		t.Fatal(err)
	}
	if got := transport2.lastCall().Model; got != "gpt-5.4" {
		t.Fatalf("fresh probe model = %q, want gpt-5.4", got)
	}
}

func TestModelScopedLimitParksUntilTriggeredProbe(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"))
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return modelScopedResponse(), nil
	})
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	if err := svc.runOnce("A", "schedule", now); err != nil {
		t.Fatal(err)
	}
	item := store.Snapshot().Auths["A"]
	if !item.Parked || item.ParkCode != "model_scoped_limit" {
		t.Fatalf("park state = %+v", item)
	}
	if !strings.Contains(item.ParkReason, "model-scoped") || !strings.Contains(item.ParkReason, "codex_bengalfox") || item.LastWarning != item.ParkReason {
		t.Fatalf("park reason = %q warning=%q", item.ParkReason, item.LastWarning)
	}
	if !item.NextRunAt.IsZero() {
		t.Fatalf("NextRunAt = %s, want zero", item.NextRunAt)
	}
	if item.Quota == nil || item.Quota.WindowSource != "model_scoped" || item.Quota.ActiveLimit != "codex_bengalfox" {
		t.Fatalf("quota = %+v", item.Quota)
	}
	if item.LastStatusCode != 200 || !item.LastSuccessAt.Equal(now) {
		t.Fatalf("success history = %+v", item)
	}

	clock.Advance(24 * time.Hour)
	now2 := clock.Now()
	if err := svc.reconcile(now2); err != nil {
		t.Fatal(err)
	}
	svc.dispatchDue(now2)
	time.Sleep(20 * time.Millisecond)
	if transport.callCount() != 1 {
		t.Fatalf("parked auth was polled again automatically; calls=%d", transport.callCount())
	}

	trigger, err := svc.Trigger("", now2)
	if err != nil {
		t.Fatalf("Trigger() error = %v", err)
	}
	if len(trigger.Accepted) != 1 || trigger.Accepted[0] != "A" {
		t.Fatalf("Trigger accepted = %+v", trigger)
	}
	item = store.Snapshot().Auths["A"]
	if item.Parked || item.ParkCode != "" || item.ParkReason != "" || item.LastWarning != "" || !item.NextRunAt.Equal(now2) {
		t.Fatalf("Trigger did not unpark/reschedule: %+v", item)
	}
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return normalWarmupResponse(now2, 5), nil
	})
	if err := svc.runOnce("A", "schedule", now2); err != nil {
		t.Fatal(err)
	}
	item = store.Snapshot().Auths["A"]
	if item.Parked || item.NextRunAt.IsZero() || !item.NextRunAt.After(now2) {
		t.Fatalf("manual probe did not recover schedule: %+v", item)
	}
	if transport.callCount() != 2 {
		t.Fatalf("callCount = %d, want 2", transport.callCount())
	}
}

func TestMissingAccountWindowParksWithExplanatoryStatus(t *testing.T) {
	cases := []struct {
		name       string
		headers    http.Header
		wantCode   string
		wantReason string
	}{
		{
			name:       "missing quota headers",
			headers:    http.Header{"Content-Type": {"application/json"}},
			wantCode:   "quota_headers_missing",
			wantReason: "X-Codex quota headers",
		},
		{
			name: "no 300 minute window",
			headers: http.Header{
				"X-Codex-Active-Limit":           {"premium"},
				"X-Codex-Primary-Window-Minutes": {"10080"},
				"X-Codex-Primary-Reset-At":       {"1787588999"},
			},
			wantCode:   "no_five_hour_window",
			wantReason: "300-minute",
		},
		{
			name: "300 minute window without reset timing",
			headers: http.Header{
				"X-Codex-Primary-Window-Minutes": {"300"},
			},
			wantCode:   "no_five_hour_window",
			wantReason: "300-minute",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
			clock := &fakeClock{t: now}
			cfg := testConfigFor(t)
			transport := &fakeTransport{}
			transport.setAuths(codexAuth("A"))
			transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
				return pluginapi.HostModelExecutionResponse{StatusCode: http.StatusOK, Headers: tc.headers}, nil
			})
			svc, store := newTestService(t, cfg, transport, clock)
			if err := svc.reconcile(now); err != nil {
				t.Fatal(err)
			}
			if err := svc.runOnce("A", "schedule", now); err != nil {
				t.Fatal(err)
			}
			item := store.Snapshot().Auths["A"]
			if !item.Parked || item.ParkCode != tc.wantCode {
				t.Fatalf("park = %+v, want code %s", item, tc.wantCode)
			}
			if !strings.Contains(item.ParkReason, tc.wantReason) || item.LastWarning != item.ParkReason {
				t.Fatalf("reason = %q, want substring %q", item.ParkReason, tc.wantReason)
			}
			if !item.NextRunAt.IsZero() {
				t.Fatalf("NextRunAt = %s, want zero", item.NextRunAt)
			}
			if item.LastStatusCode != 200 || item.LastError != "" || item.ConsecutiveFailures != 0 {
				t.Fatalf("history = %+v", item)
			}
			clock.Advance(24 * time.Hour)
			now2 := clock.Now()
			if err := svc.reconcile(now2); err != nil {
				t.Fatal(err)
			}
			svc.dispatchDue(now2)
			time.Sleep(20 * time.Millisecond)
			if transport.callCount() != 1 {
				t.Fatalf("parked auth ran automatically again")
			}
		})
	}
}

func TestTriggerSpecificAndAllRespectsInFlightAndLease(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{}
	disabledCodex := codexAuth("D")
	disabledCodex.Disabled = true
	transport.setAuths(
		codexAuth("A"),
		codexAuth("B"),
		codexAuth("G"),
		pluginapi.HostAuthFileEntry{ID: "C", Provider: "openai", Type: "openai", Status: "active"},
		disabledCodex,
	)
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	// Park G so Trigger must clear it; move A/B due state into simulated busy states.
	if err := store.Update(func(sf *stateFile) error {
		sf.Auths["A"].NextRunAt = now.Add(time.Hour)
		sf.Auths["B"].LeaseUntil = now.Add(10 * time.Minute)
		sf.Auths["G"].Parked = true
		sf.Auths["G"].ParkCode = "model_scoped_limit"
		sf.Auths["G"].ParkReason = "parked"
		sf.Auths["G"].NextRunAt = time.Time{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	svc.inFlight["A"] = struct{}{}
	svc.mu.Unlock()

	result, err := svc.Trigger("", now)
	if err != nil {
		t.Fatalf("Trigger(all) error = %v", err)
	}
	if len(result.Accepted) != 1 || result.Accepted[0] != "G" {
		t.Fatalf("accepted = %+v, want [G]", result)
	}
	if len(result.Skipped) != 2 {
		t.Fatalf("skipped = %+v, want A and B", result.Skipped)
	}
	skipped := map[string]string{}
	for _, s := range result.Skipped {
		skipped[s.AuthID] = s.Reason
	}
	if skipped["A"] != "in_flight" || skipped["B"] != "leased" {
		t.Fatalf("skipped reasons = %+v", skipped)
	}
	itemG := store.Snapshot().Auths["G"]
	if itemG.Parked || itemG.ParkCode != "" || itemG.ParkReason != "" || !itemG.NextRunAt.Equal(now) {
		t.Fatalf("G after trigger = %+v", itemG)
	}

	if _, err := svc.Trigger("A", now); err != errAuthInFlight {
		t.Fatalf("Trigger(A) = %v, want errAuthInFlight", err)
	}
	if _, err := svc.Trigger("B", now); err != errAuthLeased {
		t.Fatalf("Trigger(B) = %v, want errAuthLeased", err)
	}
	if _, err := svc.Trigger("missing", now); err != errAuthNotFound {
		t.Fatalf("Trigger(missing) = %v, want errAuthNotFound", err)
	}
	if _, err := svc.Trigger("C", now); err != errAuthNotFound {
		t.Fatalf("Trigger(C) = %v, want errAuthNotFound for untracked non-codex auth", err)
	}
	if _, err := svc.Trigger("D", now); err != errAuthNotEligible {
		t.Fatalf("Trigger(D) = %v, want errAuthNotEligible for disabled codex auth", err)
	}
	svc.stop()
	if _, err := svc.Trigger("G", now); err != errServiceStopped {
		t.Fatalf("Trigger after stop = %v, want errServiceStopped", err)
	}
}

func TestReconcileMarksRemovedAndRereadAuths(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"))
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	future := now.Add(2 * time.Hour)
	if err := store.Update(func(sf *stateFile) error {
		sf.Auths["A"].NextRunAt = future
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	transport.setAuths()
	if err := svc.reconcile(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	item := store.Snapshot().Auths["A"]
	if item.Present || item.Eligible {
		t.Fatalf("removed auth = %+v, want not present and ineligible", item)
	}
	if !item.NextRunAt.Equal(future) {
		t.Fatalf("removal lost schedule: %s", item.NextRunAt)
	}
	transport.setAuths(codexAuth("A"))
	if err := svc.reconcile(now.Add(2 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	item = store.Snapshot().Auths["A"]
	if !item.Present || !item.Eligible || !item.NextRunAt.Equal(future) {
		t.Fatalf("re-added auth = %+v, want preserved schedule", item)
	}
}

func TestNextWakeTracksDueLeaseAndInFlight(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	svc := &warmupService{inFlight: map[string]struct{}{"I": {}}}
	snap := stateFile{Auths: map[string]*authState{
		"A": {AuthID: "A", Present: true, Eligible: true, NextRunAt: now.Add(5 * time.Minute)},
		"B": {AuthID: "B", Present: true, Eligible: true, NextRunAt: now.Add(2 * time.Minute)},
		"P": {AuthID: "P", Present: true, Eligible: true, Parked: true},
		"I": {AuthID: "I", Present: true, Eligible: true, NextRunAt: now.Add(-time.Minute)},
	}}
	// I is in-flight and skipped; B remains earliest.
	if got := svc.nextWake(snap, now); !got.Equal(now.Add(2 * time.Minute)) {
		t.Fatalf("nextWake with inflight = %s, want B due", got)
	}
	delete(svc.inFlight, "I")
	snap.Auths["I"].LeaseUntil = now.Add(3 * time.Minute)
	if got := svc.nextWake(snap, now); !got.Equal(now.Add(2 * time.Minute)) {
		t.Fatalf("nextWake with leased due = %s, want B due", got)
	}
	delete(snap.Auths, "B")
	if got := svc.nextWake(snap, now); !got.Equal(now.Add(3 * time.Minute)) {
		t.Fatalf("nextWake = %s, want lease expiry", got)
	}
}

func TestSchedulerLoopFiresOnceAndStops(t *testing.T) {
	cfg := testConfigFor(t)
	cfg.ReconcileSeconds = 1
	cfg.QuietStartupDelay = 0
	cfg.FireDelaySeconds = 0
	cfg.LeaseSeconds = 10
	transport := &fakeTransport{execStarted: make(chan pluginapi.HostModelExecutionRequest, 4)}
	transport.setAuths(codexAuth("A"))
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return normalWarmupResponse(time.Now(), 7), nil
	})
	store, err := openStateStore(cfg.StateFile, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyProbeSignature(cfg.ProbeSignature(), time.Now()); err != nil {
		t.Fatal(err)
	}
	svc := newWarmupService(transport, cfg, store, time.Now)
	svc.start()
	select {
	case <-transport.execStarted:
	case <-time.After(3 * time.Second):
		svc.stop()
		t.Fatal("scheduler loop did not fire due warmup")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		item := store.Snapshot().Auths["A"]
		if item != nil && !item.NextRunAt.IsZero() && item.NextRunAt.After(time.Now()) {
			break
		}
		if time.Now().After(deadline) {
			svc.stop()
			t.Fatalf("schedule was not persisted: %+v", item)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	if transport.callCount() != 1 {
		svc.stop()
		t.Fatalf("scheduler fired %d times, want 1", transport.callCount())
	}
	stopped := make(chan struct{})
	go func() {
		svc.stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("stop did not return")
	}
}

func nestedStateConfig(t *testing.T) Config {
	t.Helper()
	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "state-dir", "state.json")
	cfg.QuietStartupDelay = 0
	return cfg
}

func breakStateStorePath(t *testing.T, path string) {
	t.Helper()
	parent := filepath.Dir(path)
	if err := os.RemoveAll(parent); err != nil {
		t.Fatalf("remove state dir: %v", err)
	}
	if err := os.WriteFile(parent, []byte("blocker"), 0o600); err != nil {
		t.Fatalf("replace state dir with file: %v", err)
	}
}

func restoreStateStorePath(t *testing.T, path string) {
	t.Helper()
	parent := filepath.Dir(path)
	if err := os.Remove(parent); err != nil {
		t.Fatalf("remove state path blocker: %v", err)
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatalf("restore state dir: %v", err)
	}
}

func TestDispatchDueRecordsPersistenceFailure(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := nestedStateConfig(t)
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"))
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	breakStateStorePath(t, cfg.StateFile)
	if err := svc.dispatchDue(now); err == nil {
		t.Fatal("dispatchDue() error = nil, want persistence failure")
	}
	if status := svc.status(); status.LastStateError == "" {
		t.Fatal("LastStateError is empty after claim persistence failure")
	}
	if transport.callCount() != 0 {
		t.Fatalf("callCount = %d, want 0 after failed claim", transport.callCount())
	}
	if lease := store.Snapshot().Auths["A"].LeaseUntil; !lease.IsZero() {
		t.Fatalf("LeaseUntil = %s, want rolled back zero", lease)
	}
	if err := svc.reconcile(now.Add(time.Minute)); err != nil {
		t.Fatalf("reconcile without state changes error = %v", err)
	}
	if status := svc.status(); status.LastStateError == "" {
		t.Fatal("LastStateError cleared by reconcile that persisted nothing")
	}
	restoreStateStorePath(t, cfg.StateFile)
	transport.setAuths(codexAuth("A"), codexAuth("B"))
	if err := svc.reconcile(now.Add(2 * time.Minute)); err != nil {
		t.Fatalf("reconcile after recovery error = %v", err)
	}
	if status := svc.status(); status.LastStateError != "" {
		t.Fatalf("LastStateError = %q after committed state write, want empty", status.LastStateError)
	}
}

func TestReconcileTracksCodexAuthByTypeAndPreservesHistoryWhenRemoved(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{}
	transport.setAuths(pluginapi.HostAuthFileEntry{
		ID:       "F",
		Provider: "openai",
		Type:     "codex",
		Status:   "active",
	})
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	item := store.Snapshot().Auths["F"]
	if item == nil || !item.Eligible || item.Provider != "codex" {
		t.Fatalf("tracked codex-by-type auth = %+v, want eligible with normalized codex provider", item)
	}
	transport.setAuths()
	if err := svc.reconcile(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	item = store.Snapshot().Auths["F"]
	if item == nil || item.Present || item.Eligible {
		t.Fatalf("removed codex-by-type auth = %+v, want retained history marked not present", item)
	}
}

func TestExecutePersistenceFailureRecorded(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := nestedStateConfig(t)
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"))
	broke := false
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		if !broke {
			breakStateStorePath(t, cfg.StateFile)
			broke = true
		}
		return normalWarmupResponse(now, 12), nil
	})
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	if err := svc.runOnce("A", "schedule", now); err != nil {
		t.Fatalf("runOnce() error = %v", err)
	}
	if status := svc.status(); status.LastStateError == "" {
		t.Fatal("LastStateError is empty after result persistence failure")
	}
	item := store.Snapshot().Auths["A"]
	if !item.LastSuccessAt.IsZero() || item.LeaseUntil.IsZero() {
		t.Fatalf("state after failed result save = %+v, want rolled-back success with lease retained", item)
	}
	restoreStateStorePath(t, cfg.StateFile)
	if err := svc.retryPendingState(); err != nil {
		t.Fatalf("retryPendingState() error = %v", err)
	}
	if status := svc.status(); status.LastStateError != "" {
		t.Fatalf("LastStateError = %q after pending result persisted, want empty", status.LastStateError)
	}
	item = store.Snapshot().Auths["A"]
	if !item.LastSuccessAt.Equal(now) || !item.LeaseUntil.IsZero() || item.NextRunAt.IsZero() {
		t.Fatalf("state after pending result retry = %+v, want applied success without lease", item)
	}
	if transport.callCount() != 1 {
		t.Fatalf("callCount = %d, want 1; pending retry must not re-run warmup", transport.callCount())
	}
}

func TestFailurePersistenceErrorRecorded(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := nestedStateConfig(t)
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"))
	broke := false
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		if !broke {
			breakStateStorePath(t, cfg.StateFile)
			broke = true
		}
		return pluginapi.HostModelExecutionResponse{}, pluginabi.NewError("host_call_failed", "upstream boom", 500)
	})
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	if err := svc.runOnce("A", "schedule", now); err != nil {
		t.Fatalf("runOnce() error = %v", err)
	}
	if status := svc.status(); status.LastStateError == "" {
		t.Fatal("LastStateError is empty after failure persistence error")
	}
	item := store.Snapshot().Auths["A"]
	if item.ConsecutiveFailures != 0 || item.LastError != "" {
		t.Fatalf("state after failed failure-save = %+v, want rolled back failure state", item)
	}
	restoreStateStorePath(t, cfg.StateFile)
	if err := svc.retryPendingState(); err != nil {
		t.Fatalf("retryPendingState() error = %v", err)
	}
	if status := svc.status(); status.LastStateError != "" {
		t.Fatalf("LastStateError = %q after pending failure persisted, want empty", status.LastStateError)
	}
	item = store.Snapshot().Auths["A"]
	if item.ConsecutiveFailures != 1 || item.LastError == "" || !item.LeaseUntil.IsZero() {
		t.Fatalf("state after pending failure retry = %+v, want applied failure without lease", item)
	}
	if transport.callCount() != 1 {
		t.Fatalf("callCount = %d, want 1; pending retry must not re-run warmup", transport.callCount())
	}
}

func TestStoppingDuringExecuteRecordsInterruptionNotFailure(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"))
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		svc.beginStop()
		return pluginapi.HostModelExecutionResponse{}, pluginabi.NewError("host_unavailable", "host API is unavailable")
	})
	if err := svc.runOnce("A", "schedule", now); err != nil {
		t.Fatalf("runOnce() error = %v", err)
	}
	item := store.Snapshot().Auths["A"]
	if !item.LeaseUntil.IsZero() || item.ConsecutiveFailures != 0 || item.LastError != "" {
		t.Fatalf("interrupted warmup state = %+v, want cleared lease without failure/backoff", item)
	}
	if !item.NextRunAt.Equal(now) {
		t.Fatalf("NextRunAt = %s, want original due time %s", item.NextRunAt, now)
	}
}

func TestStoppingDuringExecuteNon2xxRecordsInterruption(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"))
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		svc.beginStop()
		return pluginapi.HostModelExecutionResponse{StatusCode: http.StatusServiceUnavailable}, nil
	})
	if err := svc.runOnce("A", "schedule", now); err != nil {
		t.Fatalf("runOnce() error = %v", err)
	}
	item := store.Snapshot().Auths["A"]
	if !item.LeaseUntil.IsZero() || item.ConsecutiveFailures != 0 || item.LastError != "" {
		t.Fatalf("interrupted non-2xx state = %+v, want cleared lease without failure/backoff", item)
	}
	if !item.NextRunAt.Equal(now) {
		t.Fatalf("NextRunAt = %s, want original due time %s", item.NextRunAt, now)
	}
}

func TestZeroStatusCodeUsesFailureBackoff(t *testing.T) {
	for _, statusCode := range []int{0, http.StatusFound} {
		t.Run(strconv.Itoa(statusCode), func(t *testing.T) {
			now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
			clock := &fakeClock{t: now}
			cfg := testConfigFor(t)
			transport := &fakeTransport{}
			transport.setAuths(codexAuth("A"))
			resp := normalWarmupResponse(now, 12)
			resp.StatusCode = statusCode
			transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
				return resp, nil
			})
			svc, store := newTestService(t, cfg, transport, clock)
			if err := svc.reconcile(now); err != nil {
				t.Fatal(err)
			}
			if err := svc.runOnce("A", "schedule", now); err != nil {
				t.Fatalf("runOnce() error = %v", err)
			}
			item := store.Snapshot().Auths["A"]
			if item.ConsecutiveFailures != 1 || item.LastStatusCode != statusCode {
				t.Fatalf("attempt state = %+v, want failure with status %d", item, statusCode)
			}
			if item.Parked || !item.NextRunAt.Equal(now.Add(time.Duration(cfg.RetryBaseSeconds)*time.Second)) {
				t.Fatalf("scheduling state = %+v, want retry backoff", item)
			}
		})
	}
}

func TestMetadataOnlyQuotaHeadersParkAsNoFiveHourWindow(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"))
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return pluginapi.HostModelExecutionResponse{
			StatusCode: http.StatusOK,
			Headers: http.Header{
				"X-Codex-Active-Limit": {"premium"},
				"X-Codex-Plan-Type":    {"pro"},
			},
		}, nil
	})
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	if err := svc.runOnce("A", "schedule", now); err != nil {
		t.Fatalf("runOnce() error = %v", err)
	}
	item := store.Snapshot().Auths["A"]
	if !item.Parked || item.ParkCode != "no_five_hour_window" {
		t.Fatalf("park state = %+v, want no_five_hour_window for metadata-only headers", item)
	}
}

func TestModelScopedLimitWithoutNamedHeadersParks(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"))
	resetAt := strconv.FormatInt(now.Add(time.Hour).Unix(), 10)
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return pluginapi.HostModelExecutionResponse{
			StatusCode: http.StatusOK,
			Headers: http.Header{
				"X-Codex-Active-Limit":           {"codex_bengalfox"},
				"X-Codex-Plan-Type":              {"pro"},
				"X-Codex-Primary-Window-Minutes": {"300"},
				"X-Codex-Primary-Reset-At":       {resetAt},
			},
		}, nil
	})
	svc, store := newTestService(t, cfg, transport, clock)
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	if err := svc.runOnce("A", "schedule", now); err != nil {
		t.Fatalf("runOnce() error = %v", err)
	}
	item := store.Snapshot().Auths["A"]
	if !item.Parked || item.ParkCode != "model_scoped_limit" || !item.NextRunAt.IsZero() {
		t.Fatalf("park state = %+v, want model_scoped_limit with no schedule", item)
	}
}

func TestHostDoerAdapters(t *testing.T) {
	var gotMethod string
	var gotIn any
	doer := &recordingDoer{fn: func(method string, in any, out any) error {
		gotMethod = method
		gotIn = in
		switch method {
		case pluginabi.MethodHostAuthList:
			*(out.(*hostAuthListResponse)) = hostAuthListResponse{Files: []pluginapi.HostAuthFileEntry{codexAuth("A")}}
		case pluginabi.MethodHostModelExecute:
			*(out.(*pluginapi.HostModelExecutionResponse)) = pluginapi.HostModelExecutionResponse{StatusCode: 200, Headers: http.Header{"X-Test": {"1"}}}
		}
		return nil
	}}
	host := doerHost{doer: doer}
	files, err := host.AuthList()
	if err != nil || len(files) != 1 || files[0].ID != "A" {
		t.Fatalf("AuthList() = %+v,%v", files, err)
	}
	if gotMethod != pluginabi.MethodHostAuthList {
		t.Fatalf("method = %q", gotMethod)
	}
	if _, ok := gotIn.(struct{}); !ok {
		t.Fatalf("auth list input = %T, want struct{}", gotIn)
	}
	resp, err := host.ExecuteModel(pluginapi.HostModelExecutionRequest{AuthID: "A", ForcedProvider: "codex"})
	if err != nil || resp.Headers.Get("X-Test") != "1" {
		t.Fatalf("ExecuteModel() = %+v,%v", resp, err)
	}
	if gotMethod != pluginabi.MethodHostModelExecute {
		t.Fatalf("method = %q", gotMethod)
	}
	if req, ok := gotIn.(pluginapi.HostModelExecutionRequest); !ok || req.AuthID != "A" {
		t.Fatalf("execute input = %#v", gotIn)
	}
	if _, err := (doerHost{}).AuthList(); err == nil {
		t.Fatal("doerHost without doer did not fail")
	}
}

type recordingDoer struct {
	fn func(method string, in any, out any) error
}

func (r *recordingDoer) Do(method string, in, out any) error {
	return r.fn(method, in, out)
}

func init() {
	_ = pluginabi.NewError
}
