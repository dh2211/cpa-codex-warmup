package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const (
	pluginID      = "codex-warmup"
	pluginVersion = "0.1.0"

	defaultModel              = "gpt-5.4-mini"
	defaultPrompt             = "Reply with OK."
	defaultStateFile          = "~/.cli-proxy-api/codex-warmup-state.json"
	defaultFireDelaySeconds   = 2
	defaultReconcileSeconds   = 30
	defaultRetryBaseSeconds   = 60
	defaultRetryMaxSeconds    = 1800
	defaultMaxOutputTokens    = 16
	defaultLeaseSeconds       = 300
	defaultStartupDelayMs     = 1500
	entryProtocolResponses    = "openai-response"
	exitProtocolResponses     = "openai-response"
	fiveHourWindowMinutes     = 300
	fiveHourWindowDuration    = 5 * time.Hour
	maxWarmupErrorMessageSize = 512
)

// Config is the plugin-owned configuration under plugins.configs.codex-warmup.
// Host-owned keys such as enabled, priority, and store are ignored here.
type Config struct {
	Model             string `yaml:"model"`
	StateFile         string `yaml:"state_file"`
	Prompt            string `yaml:"prompt"`
	FireDelaySeconds  int    `yaml:"fire_delay_seconds"`
	ReconcileSeconds  int    `yaml:"reconcile_seconds"`
	RetryBaseSeconds  int    `yaml:"retry_base_seconds"`
	RetryMaxSeconds   int    `yaml:"retry_max_seconds"`
	LeaseSeconds      int    `yaml:"lease_seconds"`
	MaxOutputTokens   int    `yaml:"max_output_tokens"`
	QuietStartupDelay int    `yaml:"startup_delay_milliseconds"`
}

// defaultConfig returns the plugin defaults; parseConfig resolves and validates them.
func defaultConfig() Config {
	return Config{
		Model:             defaultModel,
		StateFile:         defaultStateFile,
		Prompt:            defaultPrompt,
		FireDelaySeconds:  defaultFireDelaySeconds,
		ReconcileSeconds:  defaultReconcileSeconds,
		RetryBaseSeconds:  defaultRetryBaseSeconds,
		RetryMaxSeconds:   defaultRetryMaxSeconds,
		LeaseSeconds:      defaultLeaseSeconds,
		MaxOutputTokens:   defaultMaxOutputTokens,
		QuietStartupDelay: defaultStartupDelayMs,
	}
}

func parseConfig(configYAML []byte) (Config, error) {
	cfg := defaultConfig()
	if len(strings.TrimSpace(string(configYAML))) > 0 {
		if err := yaml.Unmarshal(configYAML, &cfg); err != nil {
			return Config{}, fmt.Errorf("decode plugin config: %w", err)
		}
	}
	cfg.Model = strings.TrimSpace(cfg.Model)
	cfg.Prompt = strings.TrimSpace(cfg.Prompt)
	cfg.StateFile = strings.TrimSpace(cfg.StateFile)
	if cfg.Model == "" {
		return Config{}, fmt.Errorf("config model must not be empty")
	}
	if cfg.Prompt == "" {
		cfg.Prompt = defaultPrompt
	}
	if cfg.StateFile == "" {
		return Config{}, fmt.Errorf("config state_file must not be empty")
	}
	resolved, err := resolveStatePath(cfg.StateFile)
	if err != nil {
		return Config{}, err
	}
	cfg.StateFile = resolved
	if info, errStat := os.Stat(cfg.StateFile); errStat == nil && info.IsDir() {
		return Config{}, fmt.Errorf("config state_file points to a directory: %s", cfg.StateFile)
	}
	if cfg.FireDelaySeconds < 0 || cfg.FireDelaySeconds > 300 {
		return Config{}, fmt.Errorf("config fire_delay_seconds must be between 0 and 300")
	}
	if cfg.ReconcileSeconds < 1 || cfg.ReconcileSeconds > 3600 {
		return Config{}, fmt.Errorf("config reconcile_seconds must be between 1 and 3600")
	}
	if cfg.RetryBaseSeconds < 1 || cfg.RetryBaseSeconds > 86400 {
		return Config{}, fmt.Errorf("config retry_base_seconds must be between 1 and 86400")
	}
	if cfg.RetryMaxSeconds < cfg.RetryBaseSeconds || cfg.RetryMaxSeconds > 7*86400 {
		return Config{}, fmt.Errorf("config retry_max_seconds must be at least retry_base_seconds and at most 604800")
	}
	if cfg.LeaseSeconds < 10 || cfg.LeaseSeconds > 86400 {
		return Config{}, fmt.Errorf("config lease_seconds must be between 10 and 86400")
	}
	if cfg.MaxOutputTokens < 16 || cfg.MaxOutputTokens > 4096 {
		return Config{}, fmt.Errorf("config max_output_tokens must be between 16 and 4096")
	}
	if cfg.QuietStartupDelay < 0 || cfg.QuietStartupDelay > 60000 {
		return Config{}, fmt.Errorf("config startup_delay_milliseconds must be between 0 and 60000")
	}
	return cfg, nil
}

func resolveStatePath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("state_file is empty")
	}
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home for state_file: %w", err)
		}
		if raw == "~" {
			raw = home
		} else {
			raw = filepath.Join(home, strings.TrimPrefix(raw, "~/"))
		}
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("resolve state_file: %w", err)
	}
	return abs, nil
}

func (c Config) ProbeSignature() string {
	// Only fields that change the warmup request need a fresh window measurement when edited.
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "probe-v1\x00%s\x00%s\x00%s\x00%s\x00%d", c.Model, c.Prompt, entryProtocolResponses, exitProtocolResponses, c.MaxOutputTokens)
	return hex.EncodeToString(h.Sum(nil))
}

func configFields() []pluginapi.ConfigField {
	return []pluginapi.ConfigField{
		{Name: "model", Type: pluginapi.ConfigFieldTypeString, Default: defaultModel, Description: "Shared-quota Codex model used for the warmup request (default gpt-5.4-mini). Avoid model-specific quota models such as gpt-5.3-codex-spark."},
		{Name: "state_file", Type: pluginapi.ConfigFieldTypeString, Default: defaultStateFile, Description: "Path to the per-auth JSON state file. Relative paths resolve from the proxy process working directory."},
		{Name: "prompt", Type: pluginapi.ConfigFieldTypeString, Default: defaultPrompt, Description: "Small user prompt sent with each warmup request."},
		{Name: "max_output_tokens", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultMaxOutputTokens, Description: "Output token cap for the warmup request. Codex accepts a minimum of 16."},
		{Name: "fire_delay_seconds", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultFireDelaySeconds, Description: "Delay added after the reported reset time before firing the next warmup."},
		{Name: "reconcile_seconds", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultReconcileSeconds, Description: "How often to refresh the Codex auth list while idle."},
		{Name: "retry_base_seconds", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultRetryBaseSeconds, Description: "Initial retry delay after a failed warmup request (1–86400)."},
		{Name: "retry_max_seconds", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultRetryMaxSeconds, Description: "Maximum exponential retry delay after repeated failures (retry_base_seconds–604800)."},
		{Name: "lease_seconds", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultLeaseSeconds, Description: "Persisted in-flight lease protecting against duplicate warmups across a crash or restart."},
		{Name: "startup_delay_milliseconds", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultStartupDelayMs, Description: "Delay before the first auth reconciliation after plugin startup."},
	}
}
