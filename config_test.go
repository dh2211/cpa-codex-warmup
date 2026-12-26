package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestParseConfigDefaultsAndOverrides(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	cfg, err := parseConfig([]byte("state_file: " + statePath + "\n"))
	if err != nil {
		t.Fatalf("parseConfig() error = %v", err)
	}
	if cfg.Model != defaultModel || cfg.Prompt != defaultPrompt || cfg.MaxOutputTokens != defaultMaxOutputTokens {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	if cfg.FireDelaySeconds != defaultFireDelaySeconds || cfg.LeaseSeconds != defaultLeaseSeconds {
		t.Fatalf("timing defaults not applied: %+v", cfg)
	}
	if cfg.StateFile != statePath {
		t.Fatalf("StateFile = %q, want %q", cfg.StateFile, statePath)
	}

	cfg, err = parseConfig([]byte(strings.Join([]string{
		"state_file: " + statePath,
		"model: gpt-5.4",
		"prompt: health check",
		"max_output_tokens: 32",
		"fire_delay_seconds: 0",
		"reconcile_seconds: 5",
		"retry_base_seconds: 10",
		"retry_max_seconds: 60",
		"lease_seconds: 15",
		"startup_delay_milliseconds: 0",
		"enabled: true",
		"priority: 7",
	}, "\n")))
	if err != nil {
		t.Fatalf("parseConfig(overrides) error = %v", err)
	}
	if cfg.Model != "gpt-5.4" || cfg.Prompt != "health check" || cfg.MaxOutputTokens != 32 {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
	if cfg.FireDelaySeconds != 0 || cfg.ReconcileSeconds != 5 || cfg.LeaseSeconds != 15 || cfg.QuietStartupDelay != 0 {
		t.Fatalf("timing overrides not applied: %+v", cfg)
	}
}

func TestParseConfigRejectsInvalidValues(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	cases := []struct {
		name string
		yaml string
	}{
		{name: "empty model", yaml: "model: \"\"\nstate_file: " + statePath},
		{name: "empty state file", yaml: "model: gpt-5.4\nstate_file: \"\""},
		{name: "state file is directory", yaml: "model: gpt-5.4\nstate_file: " + t.TempDir()},
		{name: "negative fire delay", yaml: "model: gpt-5.4\nstate_file: " + statePath + "\nfire_delay_seconds: -1"},
		{name: "zero reconcile", yaml: "model: gpt-5.4\nstate_file: " + statePath + "\nreconcile_seconds: 0"},
		{name: "retry max below base", yaml: "model: gpt-5.4\nstate_file: " + statePath + "\nretry_base_seconds: 60\nretry_max_seconds: 30"},
		{name: "lease too small", yaml: "model: gpt-5.4\nstate_file: " + statePath + "\nlease_seconds: 9"},
		{name: "max output too small", yaml: "model: gpt-5.4\nstate_file: " + statePath + "\nmax_output_tokens: 15"},
		{name: "invalid yaml", yaml: "model: [unterminated"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseConfig([]byte(tc.yaml)); err == nil {
				t.Fatalf("parseConfig() accepted invalid config")
			}
		})
	}
}

func TestProbeSignatureTracksRequestShape(t *testing.T) {
	base := defaultConfig()
	sig := base.ProbeSignature()
	if len(sig) != 64 {
		t.Fatalf("ProbeSignature() length = %d, want 64", len(sig))
	}
	if got := base.ProbeSignature(); got != sig {
		t.Fatalf("ProbeSignature() not deterministic")
	}
	changes := []func(*Config){
		func(c *Config) { c.Model = "gpt-5.4" },
		func(c *Config) { c.Prompt = "different" },
		func(c *Config) { c.MaxOutputTokens = 32 },
	}
	for i, mutate := range changes {
		cfg := base
		mutate(&cfg)
		if cfg.ProbeSignature() == sig {
			t.Fatalf("change %d did not alter ProbeSignature", i)
		}
	}
	timing := base
	timing.FireDelaySeconds = 9
	timing.ReconcileSeconds = 2
	timing.RetryBaseSeconds = 5
	timing.LeaseSeconds = 99
	if timing.ProbeSignature() != sig {
		t.Fatalf("timing-only config changed ProbeSignature")
	}
}

func TestConfigFieldsContainDocumentedKeys(t *testing.T) {
	fields := configFields()
	want := map[string]bool{
		"model": true, "state_file": true, "prompt": true, "max_output_tokens": true,
		"fire_delay_seconds": true, "reconcile_seconds": true, "retry_base_seconds": true,
		"retry_max_seconds": true, "lease_seconds": true, "startup_delay_milliseconds": true,
	}
	for _, field := range fields {
		delete(want, field.Name)
	}
	if len(want) != 0 {
		t.Fatalf("missing config fields: %v", want)
	}
}
