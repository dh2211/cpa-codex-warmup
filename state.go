package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const stateSchemaVersion = 1

var errStateStoreClosed = errors.New("state store closed")

type stateFile struct {
	Version        int                   `json:"version"`
	ProbeSignature string                `json:"probe_signature,omitempty"`
	UpdatedAt      time.Time             `json:"updated_at,omitzero"`
	Auths          map[string]*authState `json:"auths"`
}

type authState struct {
	AuthID              string       `json:"auth_id"`
	AuthIndex           string       `json:"auth_index,omitempty"`
	Name                string       `json:"name,omitempty"`
	Label               string       `json:"label,omitempty"`
	Email               string       `json:"email,omitempty"`
	Provider            string       `json:"provider,omitempty"`
	Status              string       `json:"status,omitempty"`
	Disabled            bool         `json:"disabled,omitempty"`
	Unavailable         bool         `json:"unavailable,omitempty"`
	Present             bool         `json:"present"`
	Eligible            bool         `json:"eligible"`
	FirstSeenAt         time.Time    `json:"first_seen_at,omitzero"`
	LastSeenAt          time.Time    `json:"last_seen_at,omitzero"`
	NextRunAt           time.Time    `json:"next_run_at,omitzero"`
	Parked              bool         `json:"parked,omitempty"`
	ParkCode            string       `json:"park_code,omitempty"`
	ParkReason          string       `json:"park_reason,omitempty"`
	LeaseUntil          time.Time    `json:"lease_until,omitzero"`
	LastAttemptAt       time.Time    `json:"last_attempt_at,omitzero"`
	LastAttemptSource   string       `json:"last_attempt_source,omitempty"`
	LastSuccessAt       time.Time    `json:"last_success_at,omitzero"`
	LastStatusCode      int          `json:"last_status_code,omitempty"`
	LastDurationMs      int64        `json:"last_duration_ms,omitempty"`
	LastError           string       `json:"last_error,omitempty"`
	LastErrorAt         time.Time    `json:"last_error_at,omitzero"`
	LastWarning         string       `json:"last_warning,omitempty"`
	ConsecutiveFailures int          `json:"consecutive_failures,omitempty"`
	Quota               *quotaRecord `json:"quota,omitempty"`
}

type quotaRecord struct {
	WindowSource       string    `json:"window_source,omitempty"` // headers_primary, headers_secondary, model_scoped, unavailable
	WindowLabel        string    `json:"window_label,omitempty"`  // primary or secondary
	WindowMinutes      int       `json:"window_minutes,omitempty"`
	UsedPercent        *float64  `json:"used_percent,omitempty"`
	ResetAt            time.Time `json:"reset_at,omitzero"`
	ResetAfterSeconds  int       `json:"reset_after_seconds,omitempty"`
	ActiveLimit        string    `json:"active_limit,omitempty"`
	PlanType           string    `json:"plan_type,omitempty"`
	SecondaryMinutes   int       `json:"secondary_window_minutes,omitempty"`
	SecondaryResetAt   time.Time `json:"secondary_reset_at,omitzero"`
	SecondaryUsedPct   *float64  `json:"secondary_used_percent,omitempty"`
	OtherWindowSummary string    `json:"other_window_summary,omitempty"`
}

func newEmptyState(now time.Time) stateFile {
	return stateFile{
		Version:   stateSchemaVersion,
		UpdatedAt: now.UTC(),
		Auths:     make(map[string]*authState),
	}
}

func (s stateFile) clone() stateFile {
	out := stateFile{
		Version:        s.Version,
		ProbeSignature: s.ProbeSignature,
		UpdatedAt:      s.UpdatedAt,
		Auths:          make(map[string]*authState, len(s.Auths)),
	}
	for id, item := range s.Auths {
		if item == nil {
			continue
		}
		out.Auths[id] = cloneAuthState(item)
	}
	return out
}

func cloneAuthState(src *authState) *authState {
	if src == nil {
		return nil
	}
	dst := *src
	if src.Quota != nil {
		quotaCopy := *src.Quota
		if src.Quota.UsedPercent != nil {
			value := *src.Quota.UsedPercent
			quotaCopy.UsedPercent = &value
		}
		if src.Quota.SecondaryUsedPct != nil {
			value := *src.Quota.SecondaryUsedPct
			quotaCopy.SecondaryUsedPct = &value
		}
		dst.Quota = &quotaCopy
	}
	return &dst
}

type stateStore struct {
	mu   sync.RWMutex
	path string
	now  func() time.Time
	data stateFile
}

func openStateStore(path string, now func() time.Time) (*stateStore, error) {
	if now == nil {
		now = time.Now
	}
	store := &stateStore{
		path: path,
		now:  now,
		data: newEmptyState(now()),
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return store, nil
		}
		return nil, fmt.Errorf("read state file %s: %w", path, err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("state file %s is empty", path)
	}
	var loaded stateFile
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return nil, fmt.Errorf("parse state file %s: %w", path, err)
	}
	if loaded.Version != 0 && loaded.Version != stateSchemaVersion {
		return nil, fmt.Errorf("state file %s has unsupported version %d", path, loaded.Version)
	}
	if loaded.Auths == nil {
		loaded.Auths = make(map[string]*authState)
	}
	for id, item := range loaded.Auths {
		if item == nil || (item.AuthID != "" && item.AuthID != id) {
			return nil, fmt.Errorf("state file %s has invalid auth entry %q", path, id)
		}
		if item.AuthID == "" {
			item.AuthID = id
		}
	}
	loaded.Version = stateSchemaVersion
	store.data = loaded
	return store, nil
}

func (s *stateStore) Snapshot() stateFile {
	if s == nil {
		return newEmptyState(time.Now())
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data.clone()
}

func (s *stateStore) View(fn func(*stateFile)) {
	if s == nil || fn == nil {
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	fn(&s.data)
}

func (s *stateStore) Update(fn func(*stateFile) error) error {
	if s == nil || fn == nil {
		return errStateStoreClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	backup := s.data.clone()
	if err := fn(&s.data); err != nil {
		s.data = backup
		return err
	}
	if err := s.commitLocked(); err != nil {
		s.data = backup
		return err
	}
	return nil
}

// UpdateIfChanged applies fn and persists only when fn reports a change.
// In-memory updates are retained even when persistence is skipped.
func (s *stateStore) UpdateIfChanged(fn func(*stateFile) (bool, error)) (bool, error) {
	if s == nil || fn == nil {
		return false, errStateStoreClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	backup := s.data.clone()
	changed, err := fn(&s.data)
	if err != nil {
		s.data = backup
		return false, err
	}
	if !changed {
		return false, nil
	}
	if err := s.commitLocked(); err != nil {
		s.data = backup
		return false, err
	}
	return true, nil
}

func (s *stateStore) commitLocked() error {
	s.data.Version = stateSchemaVersion
	s.data.UpdatedAt = s.now().UTC()
	if err := s.saveLocked(); err != nil {
		return err
	}
	return nil
}

// ApplyProbeSignature records the probe configuration signature. When it
// changes, all existing schedules are cleared so the next reconciliation probes
// each credential again instead of waiting for a schedule measured with the old
// request shape. History fields and active leases are preserved.
func (s *stateStore) ApplyProbeSignature(signature string, now time.Time) (bool, error) {
	if s == nil {
		return false, errStateStoreClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.ProbeSignature == signature {
		return false, nil
	}
	backup := s.data.clone()
	s.data.ProbeSignature = signature
	for _, auth := range s.data.Auths {
		if auth == nil {
			continue
		}
		auth.NextRunAt = time.Time{}
		auth.Parked = false
		auth.ParkCode = ""
		auth.ParkReason = ""
		auth.LastWarning = ""
	}
	if err := s.commitLocked(); err != nil {
		s.data = backup
		return false, err
	}
	return true, nil
}

func (s *stateStore) saveLocked() error {
	if s.path == "" {
		return fmt.Errorf("state file path is empty")
	}
	parent := filepath.Dir(s.path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("create state directory %s: %w", parent, err)
	}
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(parent, "."+filepath.Base(s.path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp state file: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp state file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("replace state file %s: %w", s.path, err)
	}
	cleanup = false
	if dir, errOpen := os.Open(parent); errOpen == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func (s *stateStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}
