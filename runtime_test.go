package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func newInitializedRuntime(t *testing.T, cfg Config, transport hostTransport, clock *fakeClock) (*pluginRuntime, *stateStore) {
	t.Helper()
	store, err := openStateStore(cfg.StateFile, clock.Now)
	if err != nil {
		t.Fatalf("openStateStore() error = %v", err)
	}
	if _, err := store.ApplyProbeSignature(cfg.ProbeSignature(), clock.Now()); err != nil {
		t.Fatalf("ApplyProbeSignature() error = %v", err)
	}
	svc := newWarmupService(transport, cfg, store, clock.Now)
	rt := &pluginRuntime{
		now:         clock.Now,
		cfg:         cfg,
		transport:   transport,
		store:       store,
		svc:         svc,
		initialized: true,
	}
	return rt, store
}

func decodeManagementJSON[T any](t *testing.T, resp pluginapi.ManagementResponse) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		t.Fatalf("management response body is not JSON: %v (%s)", err, resp.Body)
	}
	return out
}

func TestManagementRegistration(t *testing.T) {
	reg := managementRegistrationResponse()
	if len(reg.Routes) != 2 {
		t.Fatalf("routes = %+v", reg.Routes)
	}
	got := map[string]string{}
	for _, route := range reg.Routes {
		got[route.Method+" "+route.Path] = route.Description
		if route.Description == "" {
			t.Errorf("route %s %s has empty description", route.Method, route.Path)
		}
		if route.Handler != nil {
			t.Errorf("route handler must be nil in registration payload")
		}
	}
	if _, ok := got["GET "+adminStatusPath]; !ok {
		t.Fatalf("missing GET status route: %+v", got)
	}
	if _, ok := got["POST "+adminRunPath]; !ok {
		t.Fatalf("missing POST run route: %+v", got)
	}
	if len(reg.Resources) != 1 || reg.Resources[0].Path != resourceStatusPath || reg.Resources[0].Menu == "" {
		t.Fatalf("resources = %+v", reg.Resources)
	}
}

func TestManagementStatusAndDashboard(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"))
	transport.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return normalWarmupResponse(now, 33), nil
	})
	rt, store := newInitializedRuntime(t, cfg, transport, clock)
	svc := rt.svc
	if err := svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	if err := svc.runOnce("A", "schedule", now); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(sf *stateFile) error {
		item := sf.Auths["A"]
		item.Label = `<b>Label A</b>`
		item.LastWarning = `<script>alert(1)</script>`
		item.ParkReason = `<img src=x onerror=alert(2)>`
		item.ParkCode = "test_warning"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	resp := rt.handleManagement(managementRequest{Method: http.MethodGet, Path: "/v0/management/codex-warmup/status"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status code = %d, body=%s", resp.StatusCode, resp.Body)
	}
	if got := resp.Headers.Get("Content-Type"); !strings.Contains(got, "application/json") {
		t.Fatalf("Content-Type = %q", got)
	}
	if strings.Contains(string(resp.Body), cfg.StateFile) {
		t.Fatalf("status JSON leaked state file path")
	}
	status := decodeManagementJSON[statusResponse](t, resp)
	if !status.Initialized || status.Closed || status.Quiesced {
		t.Fatalf("status flags = %+v", status)
	}
	if status.Config == nil || status.Config.Model != cfg.Model || status.Config.ProbeSignature == "" {
		t.Fatalf("status config = %+v", status.Config)
	}
	if len(status.Auths) != 1 || status.Auths[0].AuthID != "A" || status.Auths[0].Quota == nil {
		t.Fatalf("status auths = %+v", status.Auths)
	}
	if status.Auths[0].Quota.WindowMinutes != 300 || status.Auths[0].Quota.UsedPercent == nil || *status.Auths[0].Quota.UsedPercent != 33 {
		t.Fatalf("status quota = %+v", status.Auths[0].Quota)
	}
	if status.Summary.Total != 1 || status.Summary.Eligible != 1 || status.Summary.Present != 1 {
		t.Fatalf("summary = %+v", status.Summary)
	}

	dashboard := rt.handleManagement(managementRequest{Method: http.MethodGet, Path: "/v0/resource/plugins/codex-warmup/status"})
	if dashboard.StatusCode != http.StatusOK {
		t.Fatalf("dashboard status = %d", dashboard.StatusCode)
	}
	if got := dashboard.Headers.Get("Content-Type"); !strings.Contains(got, "text/html") {
		t.Fatalf("dashboard Content-Type = %q", got)
	}
	body := string(dashboard.Body)
	if !strings.Contains(body, "Codex Warmup") || !strings.Contains(body, "Label A") || !strings.Contains(body, "headers_primary") {
		t.Fatalf("dashboard missing expected content")
	}
	for _, raw := range []string{"<b>Label A</b>", "<script>alert(1)</script>", "<img src=x onerror=alert(2)>"} {
		if strings.Contains(body, raw) {
			t.Fatalf("dashboard did not escape %q", raw)
		}
	}
	if strings.Contains(body, cfg.StateFile) {
		t.Fatalf("dashboard leaked state file path")
	}
	if resp := rt.handleManagement(managementRequest{Method: http.MethodGet, Path: "/status"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("relative resource path status = %d", resp.StatusCode)
	}

	// Malformed or mismatched paths/methods.
	if resp := rt.handleManagement(managementRequest{Method: http.MethodPost, Path: "/v0/management/codex-warmup/status"}); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", resp.StatusCode)
	}
	if resp := rt.handleManagement(managementRequest{Method: http.MethodGet, Path: "/v0/management/codex-warmup/run"}); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET run = %d, want 405", resp.StatusCode)
	}
	if resp := rt.handleManagement(managementRequest{Method: http.MethodGet, Path: "/v0/management/unknown"}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown route = %d, want 404", resp.StatusCode)
	} else {
		errBody := decodeManagementJSON[managementErrorResponse](t, resp)
		if errBody.OK || errBody.Error.Code != "not_found" {
			t.Fatalf("unknown route error = %+v", errBody)
		}
	}
	if resp := rt.handleManagement(managementRequest{Method: http.MethodGet, Path: "/v0/management/codex-warmup/status?ignored=1"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("status with query = %d", resp.StatusCode)
	}
}

func TestManagementRunEndpoint(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfg := testConfigFor(t)
	transport := &fakeTransport{}
	transport.setAuths(codexAuth("A"), codexAuth("B"), pluginapi.HostAuthFileEntry{ID: "C", Provider: "openai", Type: "openai", Status: "active"})
	rt, store := newInitializedRuntime(t, cfg, transport, clock)
	if err := rt.svc.reconcile(now); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(sf *stateFile) error {
		for _, id := range []string{"A", "B"} {
			item := sf.Auths[id]
			item.Parked = true
			item.ParkCode = "model_scoped_limit"
			item.ParkReason = "parked"
			item.NextRunAt = time.Time{}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	resp := rt.handleManagement(managementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/codex-warmup/run",
		Body:   []byte(`{"auth_id":"A"}`),
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("run A status = %d body=%s", resp.StatusCode, resp.Body)
	}
	var runResp struct {
		OK       bool     `json:"ok"`
		Accepted []string `json:"accepted_auth_ids"`
		Message  string   `json:"message"`
		AuthID   string   `json:"auth_id"`
	}
	runResp = decodeManagementJSON[struct {
		OK       bool     `json:"ok"`
		Accepted []string `json:"accepted_auth_ids"`
		Message  string   `json:"message"`
		AuthID   string   `json:"auth_id"`
	}](t, resp)
	if !runResp.OK || len(runResp.Accepted) != 1 || runResp.Accepted[0] != "A" || runResp.AuthID != "A" || runResp.Message == "" {
		t.Fatalf("run A response = %+v", runResp)
	}
	itemA := store.Snapshot().Auths["A"]
	if itemA.Parked || itemA.ParkCode != "" || !itemA.NextRunAt.Equal(now) {
		t.Fatalf("A after manual probe = %+v", itemA)
	}

	// Persisted lease blocks a specific manual probe.
	if err := store.Update(func(sf *stateFile) error {
		sf.Auths["A"].LeaseUntil = now.Add(5 * time.Minute)
		sf.Auths["A"].Parked = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	resp = rt.handleManagement(managementRequest{Method: http.MethodPost, Path: "/v0/management/codex-warmup/run", Body: []byte(`{"auth_id":"A"}`)})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("run leased status = %d body=%s", resp.StatusCode, resp.Body)
	}
	if errBody := decodeManagementJSON[managementErrorResponse](t, resp); errBody.Error.Code != "auth_leased" {
		t.Fatalf("leased error = %+v", errBody)
	}
	if err := store.Update(func(sf *stateFile) error {
		sf.Auths["A"].LeaseUntil = time.Time{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// In-flight map blocks a specific manual probe.
	rt.svc.mu.Lock()
	rt.svc.inFlight["A"] = struct{}{}
	rt.svc.mu.Unlock()
	resp = rt.handleManagement(managementRequest{Method: http.MethodPost, Path: "/v0/management/codex-warmup/run", Body: []byte(`{"auth_id":"A"}`)})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("run inflight status = %d body=%s", resp.StatusCode, resp.Body)
	}
	if errBody := decodeManagementJSON[managementErrorResponse](t, resp); errBody.Error.Code != "auth_in_flight" {
		t.Fatalf("in-flight error = %+v", errBody)
	}
	rt.svc.mu.Lock()
	delete(rt.svc.inFlight, "A")
	rt.svc.mu.Unlock()

	// Error mapping.
	if resp := rt.handleManagement(managementRequest{Method: http.MethodPost, Path: "/v0/management/codex-warmup/run", Body: []byte(`{"auth_id":"missing"}`)}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("run missing status = %d", resp.StatusCode)
	} else if errBody := decodeManagementJSON[managementErrorResponse](t, resp); errBody.Error.Code != "auth_not_found" {
		t.Fatalf("missing error = %+v", errBody)
	}
	if resp := rt.handleManagement(managementRequest{Method: http.MethodPost, Path: "/v0/management/codex-warmup/run", Body: []byte(`{"auth_id":"C"}`)}); resp.StatusCode != http.StatusConflict {
		t.Fatalf("run ineligible status = %d", resp.StatusCode)
	} else if errBody := decodeManagementJSON[managementErrorResponse](t, resp); errBody.Error.Code != "auth_not_eligible" {
		t.Fatalf("ineligible error = %+v", errBody)
	}
	if resp := rt.handleManagement(managementRequest{Method: http.MethodPost, Path: "/v0/management/codex-warmup/run", Body: []byte(`{bad`)}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid JSON status = %d", resp.StatusCode)
	} else if errBody := decodeManagementJSON[managementErrorResponse](t, resp); errBody.Error.Code != "invalid_json" {
		t.Fatalf("invalid JSON error = %+v", errBody)
	}

	// All-auth run skips in-flight and leased auths and clears parked state on accepted auths.
	if err := store.Update(func(sf *stateFile) error {
		sf.Auths["A"].Parked = true
		sf.Auths["A"].NextRunAt = time.Time{}
		sf.Auths["B"].LeaseUntil = now.Add(5 * time.Minute)
		sf.Auths["B"].NextRunAt = time.Time{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	resp = rt.handleManagement(managementRequest{Method: http.MethodPost, Path: "/v0/management/codex-warmup/run", Query: url.Values{"auth_id": {"A"}}})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("query run A status = %d body=%s", resp.StatusCode, resp.Body)
	}
	if err := store.Update(func(sf *stateFile) error {
		sf.Auths["A"].Parked = true
		sf.Auths["A"].NextRunAt = time.Time{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	resp = rt.handleManagement(managementRequest{Method: http.MethodPost, Path: "/v0/management/codex-warmup/run"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("run all status = %d body=%s", resp.StatusCode, resp.Body)
	}
	runAll := decodeManagementJSON[struct {
		Accepted []string      `json:"accepted_auth_ids"`
		Skipped  []triggerSkip `json:"skipped"`
	}](t, resp)
	if len(runAll.Accepted) != 1 || runAll.Accepted[0] != "A" {
		t.Fatalf("run all accepted = %+v", runAll)
	}
	if len(runAll.Skipped) != 1 || runAll.Skipped[0].AuthID != "B" || runAll.Skipped[0].Reason != "leased" {
		t.Fatalf("run all skipped = %+v", runAll.Skipped)
	}
	itemA = store.Snapshot().Auths["A"]
	if itemA.Parked || !itemA.NextRunAt.Equal(now) {
		t.Fatalf("run all A = %+v", itemA)
	}
	itemB := store.Snapshot().Auths["B"]
	if !itemB.Parked || !itemB.LeaseUntil.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("skipped B was mutated: %+v", itemB)
	}
}

func TestRuntimeRegisterQuiesceReconfigureShutdown(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: now}
	cfgA := testConfigFor(t)
	cfgA.ReconcileSeconds = 30
	transportA := &fakeTransport{execStarted: make(chan pluginapi.HostModelExecutionRequest, 4)}
	transportA.setAuths(codexAuth("A"))
	transportA.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return normalWarmupResponse(now, 4), nil
	})
	rt := newPluginRuntime()
	rt.now = clock.Now
	if err := rt.register(transportA, cfgA); err != nil {
		t.Fatalf("register() error = %v", err)
	}
	select {
	case <-transportA.execStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("register did not start scheduler/warmup")
	}
	waitFor(t, 2*time.Second, func() bool {
		snap := rt.store.Snapshot()
		item := snap.Auths["A"]
		return item != nil && !item.NextRunAt.IsZero() && item.LastSuccessAt.Equal(now)
	})
	status := rt.status()
	if !status.Initialized || status.Quiesced || status.Closed || status.Config == nil || status.Config.Model != cfgA.Model {
		t.Fatalf("status after register = %+v", status)
	}

	rt.quiesce()
	status = rt.status()
	if !status.Quiesced || !status.Service.Stopped {
		t.Fatalf("status after quiesce = %+v", status)
	}

	// A failed reconfigure (new state file is corrupt) must leave the old runtime intact.
	cfgBad := cfgA
	badPath := filepath.Join(t.TempDir(), "corrupt.json")
	if err := os.WriteFile(badPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgBad.StateFile = badPath
	rt.transport = transportA // keep status accessible; configure not called
	if err := rt.reconfigure(transportA, cfgBad); err == nil {
		t.Fatal("reconfigure with corrupt state file succeeded")
	}
	if changes := rt.status(); changes.Config == nil || changes.Config.Model != cfgA.Model {
		t.Fatalf("failed reconfigure mutated runtime config: %+v", changes)
	}

	// Changing the model changes the probe signature and triggers a fresh probe.
	cfgB := cfgA
	cfgB.Model = "gpt-5.4"
	transportB := &fakeTransport{execStarted: make(chan pluginapi.HostModelExecutionRequest, 4)}
	transportB.setAuths(codexAuth("A"))
	transportB.setRespond(func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
		return normalWarmupResponse(now, 8), nil
	})
	if err := rt.reconfigure(transportB, cfgB); err != nil {
		t.Fatalf("reconfigure() error = %v", err)
	}
	select {
	case req := <-transportB.execStarted:
		if req.Model != "gpt-5.4" {
			t.Fatalf("reconfigure warmup model = %q, want gpt-5.4", req.Model)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reconfigure did not trigger fresh probe")
	}
	waitFor(t, 2*time.Second, func() bool {
		item := rt.store.Snapshot().Auths["A"]
		return item != nil && item.Quota != nil && item.Quota.UsedPercent != nil && *item.Quota.UsedPercent == 8 && !item.NextRunAt.IsZero()
	})
	status = rt.status()
	if status.Quiesced || status.Config == nil || status.Config.Model != "gpt-5.4" {
		t.Fatalf("status after reconfigure = %+v", status)
	}
	if status.Auths[0].FirstSeenAt.IsZero() || status.Auths[0].LastSuccessAt.IsZero() {
		t.Fatalf("history lost after reconfigure: %+v", status.Auths[0])
	}

	rt.shutdown()
	status = rt.status()
	if !status.Closed || !status.Service.Stopped {
		t.Fatalf("status after shutdown = %+v", status)
	}
	if err := rt.reconfigure(transportB, cfgB); err == nil {
		t.Fatal("reconfigure after shutdown succeeded")
	}
	if _, err := rt.trigger("A"); err == nil {
		t.Fatal("trigger after shutdown succeeded")
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not satisfied before timeout")
}

type fakeHostDoer struct {
	mu          sync.Mutex
	auths       []pluginapi.HostAuthFileEntry
	execs       []pluginapi.HostModelExecutionRequest
	execStarted chan pluginapi.HostModelExecutionRequest
	listCalls   int
}

func (f *fakeHostDoer) Do(method string, in, out any) error {
	switch method {
	case pluginabi.MethodHostAuthList:
		f.mu.Lock()
		f.listCalls++
		files := append([]pluginapi.HostAuthFileEntry(nil), f.auths...)
		f.mu.Unlock()
		*(out.(*hostAuthListResponse)) = hostAuthListResponse{Files: files}
		return nil
	case pluginabi.MethodHostModelExecute:
		req := in.(pluginapi.HostModelExecutionRequest)
		f.mu.Lock()
		f.execs = append(f.execs, req)
		started := f.execStarted
		f.mu.Unlock()
		if started != nil {
			select {
			case started <- req:
			default:
			}
		}
		*(out.(*pluginapi.HostModelExecutionResponse)) = normalWarmupResponse(time.Now(), 1)
		return nil
	default:
		return errors.New("unsupported method " + method)
	}
}

func TestDispatchRPCPluginLifecycleAndManagement(t *testing.T) {
	oldRuntime := runtimeSingleton
	defer func() { runtimeSingleton = oldRuntime }()
	runtimeSingleton = newPluginRuntime()

	if _, err := dispatchRPC("no.such.method", rpcRequest{}, nil); err == nil {
		t.Fatal("unknown method succeeded")
	} else {
		var perr *pluginabi.Error
		if !errors.As(err, &perr) || perr.Code != "unknown_method" {
			t.Fatalf("unknown method error = %v", err)
		}
	}

	// Invalid config fails before initializing runtime.
	invalidYAML := []byte("state_file: \"\"\n")
	if _, err := dispatchRPC(pluginabi.MethodPluginRegister, rpcRequest{raw: mustJSON(t, lifecycleRequest{ConfigYAML: invalidYAML})}, &fakeHostDoer{}); err == nil {
		t.Fatal("register with invalid config succeeded")
	} else {
		var perr *pluginabi.Error
		if !errors.As(err, &perr) || perr.Code != "invalid_config" {
			t.Fatalf("invalid config error = %v", err)
		}
	}

	statePath := filepath.Join(t.TempDir(), "state.json")
	cfgYAML := []byte("state_file: " + statePath + "\nstartup_delay_milliseconds: 0\nreconcile_seconds: 30\n")
	doer := &fakeHostDoer{}
	regAny, err := dispatchRPC(pluginabi.MethodPluginRegister, rpcRequest{raw: mustJSON(t, lifecycleRequest{ConfigYAML: cfgYAML})}, doer)
	if err != nil {
		t.Fatalf("register() error = %v", err)
	}
	reg, ok := regAny.(registration)
	if !ok {
		t.Fatalf("register result type = %T", regAny)
	}
	if reg.SchemaVersion != pluginabi.SchemaVersion || reg.Metadata.Name != pluginID || reg.Metadata.Version != pluginVersion || reg.Metadata.Author == "" || reg.Metadata.GitHubRepository == "" {
		t.Fatalf("registration metadata = %+v", reg)
	}
	if !reg.Capabilities.ManagementAPI {
		t.Fatalf("management API capability not declared")
	}
	if len(reg.Metadata.ConfigFields) == 0 {
		t.Fatalf("config fields not declared")
	}

	mregAny, err := dispatchRPC(pluginabi.MethodManagementRegister, rpcRequest{}, nil)
	if err != nil {
		t.Fatalf("management.register error = %v", err)
	}
	if mreg, ok := mregAny.(managementRegistration); !ok || len(mreg.Routes) != 2 || len(mreg.Resources) != 1 {
		t.Fatalf("management registration = %#v", mregAny)
	}

	handleReq := managementRequest{Method: http.MethodGet, Path: "/v0/management/codex-warmup/status"}
	handleResult, err := dispatchRPC(pluginabi.MethodManagementHandle, rpcRequest{raw: mustJSON(t, handleReq)}, nil)
	if err != nil {
		t.Fatalf("management.handle error = %v", err)
	}
	mresp, ok := handleResult.(pluginapi.ManagementResponse)
	if !ok {
		t.Fatalf("management.handle result type = %T", handleResult)
	}
	if mresp.StatusCode != http.StatusOK {
		t.Fatalf("management status code = %d body=%s", mresp.StatusCode, mresp.Body)
	}
	status := decodeManagementJSON[statusResponse](t, mresp)
	if !status.Initialized || status.Config == nil || status.Config.Model != defaultModel {
		t.Fatalf("management status = %+v", status)
	}

	runReq := managementRequest{Method: http.MethodPost, Path: "/v0/management/codex-warmup/run", Body: []byte(`{}`)}
	runResult, err := dispatchRPC(pluginabi.MethodManagementHandle, rpcRequest{raw: mustJSON(t, runReq)}, nil)
	if err != nil {
		t.Fatalf("management.handle run error = %v", err)
	}
	runResp, ok := runResult.(pluginapi.ManagementResponse)
	if !ok || runResp.StatusCode != http.StatusAccepted {
		t.Fatalf("management run response = %#v", runResult)
	}

	if _, err := dispatchRPC(pluginabi.MethodPluginQuiesce, rpcRequest{}, nil); err != nil {
		t.Fatalf("quiesce error = %v", err)
	}
	if _, err := dispatchRPC(pluginabi.MethodPluginShutdown, rpcRequest{}, nil); err != nil {
		t.Fatalf("shutdown error = %v", err)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestManagementRequestJSONBase64BodyCompatibility(t *testing.T) {
	// Host RPC JSON encodes ManagementRequest.Body as base64; ensure decoding via
	// the local managementRequest shape preserves the body bytes.
	body := []byte(`{"auth_id":"A"}`)
	wireJSON := []byte(`{"Method":"POST","Path":"/v0/management/codex-warmup/run","Headers":{},"Query":{},"Body":"` + base64.StdEncoding.EncodeToString(body) + `"}`)
	var req managementRequest
	if err := json.Unmarshal(wireJSON, &req); err != nil {
		t.Fatal(err)
	}
	if string(req.Body) != string(body) {
		t.Fatalf("decoded body = %q, want %q", req.Body, body)
	}
}

func TestPathHelpers(t *testing.T) {
	if got := normalizeHTTPPath("/v0/management/codex-warmup/status/?x=1"); got != "/v0/management/codex-warmup/status" {
		t.Fatalf("normalizeHTTPPath = %q", got)
	}
	if got := normalizeHTTPPath(""); got != "/" {
		t.Fatalf("normalizeHTTPPath empty = %q", got)
	}
	if !isResourceDashboardPath("/v0/resource/plugins/codex-warmup/status") ||
		!isResourceDashboardPath("/status") ||
		!isResourceDashboardPath("/plugins/codex-warmup/status") {
		t.Fatal("expected resource dashboard paths not recognized")
	}
	if isResourceDashboardPath("/v0/management/codex-warmup/status") {
		t.Fatal("management status path misclassified as resource")
	}
}
