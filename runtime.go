package main

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

type pluginRuntime struct {
	lifecycleMu sync.Mutex
	mu          sync.Mutex
	now         func() time.Time
	cfg         Config
	transport   hostTransport
	store       *stateStore
	svc         *warmupService
	initialized bool
	quiesced    bool
	closed      bool
}

func newPluginRuntime() *pluginRuntime {
	return &pluginRuntime{now: time.Now}
}

func (rt *pluginRuntime) configure(transport hostTransport, cfg Config) error {
	if transport == nil {
		return fmt.Errorf("host callback transport is unavailable")
	}
	rt.lifecycleMu.Lock()
	defer rt.lifecycleMu.Unlock()

	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return fmt.Errorf("plugin runtime is shut down")
	}
	store := rt.store
	if !rt.initialized || store == nil || store.Path() != cfg.StateFile {
		opened, err := openStateStore(cfg.StateFile, rt.now)
		if err != nil {
			rt.mu.Unlock()
			return err
		}
		store = opened
	}
	oldCfg := rt.cfg
	oldTransport := rt.transport
	oldStore := rt.store
	oldSvc := rt.svc
	wasQuiesced := rt.quiesced
	if oldSvc != nil {
		oldSvc.beginStop()
	}
	rt.mu.Unlock()

	if oldSvc != nil {
		oldSvc.waitStop()
	}
	if _, err := store.ApplyProbeSignature(cfg.ProbeSignature(), rt.now()); err != nil {
		if !wasQuiesced && oldSvc != nil && oldTransport != nil && oldStore != nil {
			restarted := newWarmupService(oldTransport, oldCfg, oldStore, rt.now)
			restarted.start()
			rt.mu.Lock()
			rt.svc = restarted
			rt.mu.Unlock()
		}
		return err
	}
	svc := newWarmupService(transport, cfg, store, rt.now)
	svc.start()
	rt.mu.Lock()
	rt.cfg = cfg
	rt.transport = transport
	rt.store = store
	rt.svc = svc
	rt.initialized = true
	rt.quiesced = false
	rt.mu.Unlock()
	return nil
}

func (rt *pluginRuntime) register(transport hostTransport, cfg Config) error {
	return rt.configure(transport, cfg)
}

func (rt *pluginRuntime) reconfigure(transport hostTransport, cfg Config) error {
	return rt.configure(transport, cfg)
}

func (rt *pluginRuntime) quiesce() {
	rt.lifecycleMu.Lock()
	defer rt.lifecycleMu.Unlock()
	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return
	}
	rt.quiesced = true
	svc := rt.svc
	if svc != nil {
		svc.beginStop()
	}
	rt.mu.Unlock()
	if svc != nil {
		svc.waitStop()
	}
}

func (rt *pluginRuntime) shutdown() {
	rt.lifecycleMu.Lock()
	defer rt.lifecycleMu.Unlock()
	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return
	}
	rt.closed = true
	svc := rt.svc
	if svc != nil {
		svc.beginStop()
	}
	rt.mu.Unlock()
	if svc != nil {
		svc.waitStop()
	}
}

func (rt *pluginRuntime) trigger(authID string) (triggerResult, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.closed {
		return triggerResult{}, fmt.Errorf("%w: plugin runtime is shut down", errServiceStopped)
	}
	if !rt.initialized || rt.svc == nil {
		return triggerResult{}, errServiceStopped
	}
	return rt.svc.Trigger(authID, rt.now())
}

type configStatus struct {
	Model                   string `json:"model"`
	Prompt                  string `json:"prompt"`
	MaxOutputTokens         int    `json:"max_output_tokens"`
	FireDelaySeconds        int    `json:"fire_delay_seconds"`
	ReconcileSeconds        int    `json:"reconcile_seconds"`
	RetryBaseSeconds        int    `json:"retry_base_seconds"`
	RetryMaxSeconds         int    `json:"retry_max_seconds"`
	LeaseSeconds            int    `json:"lease_seconds"`
	StartupDelayMillisecond int    `json:"startup_delay_milliseconds"`
	ProbeSignature          string `json:"probe_signature"`
}

type authStatus struct {
	authState
	InFlight    bool `json:"in_flight"`
	Due         bool `json:"due"`
	LeaseActive bool `json:"lease_active"`
}

type statusSummary struct {
	Total      int `json:"total"`
	Present    int `json:"present"`
	Eligible   int `json:"eligible"`
	Parked     int `json:"parked"`
	InFlight   int `json:"in_flight"`
	Due        int `json:"due"`
	Leased     int `json:"leased"`
	WithErrors int `json:"with_errors"`
}

type statusResponse struct {
	Plugin      string        `json:"plugin"`
	Version     string        `json:"version"`
	GeneratedAt time.Time     `json:"generated_at"`
	Initialized bool          `json:"initialized"`
	Quiesced    bool          `json:"quiesced"`
	Closed      bool          `json:"closed"`
	Config      *configStatus `json:"config,omitempty"`
	Service     serviceStatus `json:"service"`
	Summary     statusSummary `json:"summary"`
	Auths       []authStatus  `json:"auths"`
}

func (rt *pluginRuntime) status() statusResponse {
	rt.mu.Lock()
	initialized := rt.initialized
	quiesced := rt.quiesced
	closed := rt.closed
	cfg := rt.cfg
	svc := rt.svc
	store := rt.store
	now := rt.now().UTC()
	rt.mu.Unlock()

	out := statusResponse{
		Plugin:      pluginID,
		Version:     pluginVersion,
		GeneratedAt: now,
		Initialized: initialized,
		Quiesced:    quiesced,
		Closed:      closed,
		Auths:       make([]authStatus, 0),
	}
	if initialized {
		out.Config = &configStatus{
			Model:                   cfg.Model,
			Prompt:                  cfg.Prompt,
			MaxOutputTokens:         cfg.MaxOutputTokens,
			FireDelaySeconds:        cfg.FireDelaySeconds,
			ReconcileSeconds:        cfg.ReconcileSeconds,
			RetryBaseSeconds:        cfg.RetryBaseSeconds,
			RetryMaxSeconds:         cfg.RetryMaxSeconds,
			LeaseSeconds:            cfg.LeaseSeconds,
			StartupDelayMillisecond: cfg.QuietStartupDelay,
			ProbeSignature:          cfg.ProbeSignature(),
		}
	}
	if svc != nil {
		out.Service = svc.status()
	}
	if store == nil {
		return out
	}
	snap := store.Snapshot()
	inFlight := make(map[string]struct{}, len(out.Service.InFlight))
	for _, id := range out.Service.InFlight {
		inFlight[id] = struct{}{}
	}
	ids := make([]string, 0, len(snap.Auths))
	for id := range snap.Auths {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		item := snap.Auths[id]
		if item == nil {
			continue
		}
		_, activeFlight := inFlight[id]
		leaseActive := item.LeaseUntil.After(now)
		due := item.Eligible && item.Present && !item.Parked && (item.NextRunAt.IsZero() || !item.NextRunAt.After(now))
		entry := authStatus{
			authState:   *item,
			InFlight:    activeFlight,
			Due:         due,
			LeaseActive: leaseActive,
		}
		out.Auths = append(out.Auths, entry)
		out.Summary.Total++
		if item.Present {
			out.Summary.Present++
		}
		if item.Eligible {
			out.Summary.Eligible++
		}
		if item.Eligible && item.Parked {
			out.Summary.Parked++
		}
		if activeFlight {
			out.Summary.InFlight++
		}
		if due {
			out.Summary.Due++
		}
		if leaseActive {
			out.Summary.Leased++
		}
		if item.LastError != "" || item.LastWarning != "" {
			out.Summary.WithErrors++
		}
	}
	return out
}
