package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func testTime(base time.Time) func() time.Time {
	return func() time.Time { return base }
}

func TestStateStoreRoundTripAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	now := time.Date(2026, 12, 26, 1, 2, 3, 0, time.UTC)
	store, err := openStateStore(path, testTime(now))
	if err != nil {
		t.Fatalf("openStateStore() error = %v", err)
	}
	used := 12.5
	if err := store.Update(func(sf *stateFile) error {
		sf.Auths["auth-a"] = &authState{
			AuthID:        "auth-a",
			AuthIndex:     "idx-a",
			Name:          "a.json",
			Provider:      "codex",
			Present:       true,
			Eligible:      true,
			Quota:         &quotaRecord{WindowSource: "headers_primary", UsedPercent: &used, WindowMinutes: 300},
			NextRunAt:     now.Add(time.Hour),
			LastSuccessAt: now,
		}
		return nil
	}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat state file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("state file perm = %o, want 600", perm)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range entries {
		if entry.Name() != filepath.Base(path) {
			t.Fatalf("unexpected temp file left behind: %s", entry.Name())
		}
	}

	reloaded, err := openStateStore(path, testTime(now.Add(time.Minute)))
	if err != nil {
		t.Fatalf("openStateStore(reload) error = %v", err)
	}
	snap := reloaded.Snapshot()
	item := snap.Auths["auth-a"]
	if item == nil || item.Quota == nil || item.Quota.UsedPercent == nil || *item.Quota.UsedPercent != 12.5 {
		t.Fatalf("reloaded auth = %+v", item)
	}
	if !item.NextRunAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("NextRunAt = %s, want %s", item.NextRunAt, now.Add(time.Hour))
	}
}

func TestStateStoreUpdateRollbacksOnErrorAndSaveFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	now := time.Date(2026, 12, 26, 1, 2, 3, 0, time.UTC)
	store, err := openStateStore(path, testTime(now))
	if err != nil {
		t.Fatalf("openStateStore() error = %v", err)
	}
	callbackErr := errors.New("callback failed")
	err = store.Update(func(sf *stateFile) error {
		sf.Auths["temp"] = &authState{AuthID: "temp"}
		return callbackErr
	})
	if !errors.Is(err, callbackErr) {
		t.Fatalf("Update() error = %v, want callbackErr", err)
	}
	if len(store.Snapshot().Auths) != 0 {
		t.Fatalf("callback failure did not roll back")
	}

	parent := filepath.Join(t.TempDir(), "state-dir")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	badPath := filepath.Join(parent, "state.json")
	badStore, err := openStateStore(badPath, testTime(now))
	if err != nil {
		t.Fatalf("openStateStore(badPath) error = %v", err)
	}
	if err := os.Remove(parent); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(parent, []byte("blocker"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := badStore.Update(func(sf *stateFile) error {
		sf.Auths["a"] = &authState{AuthID: "a"}
		return nil
	}); err == nil {
		t.Fatal("Update() succeeded despite invalid parent path")
	}
	if len(badStore.Snapshot().Auths) != 0 {
		t.Fatal("save failure did not roll back in-memory state")
	}
}

func TestStateStoreRejectsInvalidFiles(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"corrupt":             "{not-json",
		"empty":               "",
		"unsupported version": `{"version":99,"auths":{}}`,
		"invalid auth id":     `{"version":1,"auths":{"a":{"auth_id":"b"}}}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, name+".json")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := openStateStore(path, testTime(time.Now())); err == nil {
				t.Fatalf("openStateStore() accepted invalid %s file", name)
			}
		})
	}
}

func TestStateStoreApplyProbeSignatureResetsScheduleButKeepsHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	now := time.Date(2026, 12, 26, 1, 2, 3, 0, time.UTC)
	store, err := openStateStore(path, testTime(now))
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := store.ApplyProbeSignature("sig-a", now); err != nil || !changed {
		t.Fatalf("ApplyProbeSignature(sig-a) = %v,%v want true,nil", changed, err)
	}
	used := 55.0
	resetAt := now.Add(2 * time.Hour)
	if err := store.Update(func(sf *stateFile) error {
		sf.Auths["a"] = &authState{
			AuthID:              "a",
			Present:             true,
			Eligible:            true,
			FirstSeenAt:         now.Add(-time.Hour),
			LastSuccessAt:       now,
			LastAttemptAt:       now,
			LastStatusCode:      200,
			LastError:           "old error",
			LastWarning:         "old warning",
			ConsecutiveFailures: 2,
			NextRunAt:           resetAt,
			Parked:              true,
			ParkCode:            "model_scoped_limit",
			ParkReason:          "old park",
			LeaseUntil:          now.Add(5 * time.Minute),
			Quota:               &quotaRecord{WindowSource: "headers_primary", UsedPercent: &used, ResetAt: resetAt},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.ApplyProbeSignature("sig-a", now); err != nil || changed {
		t.Fatalf("same signature changed = %v, err=%v", changed, err)
	}
	if changed, err := store.ApplyProbeSignature("sig-b", now); err != nil || !changed {
		t.Fatalf("new signature changed = %v, err=%v", changed, err)
	}
	snap := store.Snapshot()
	if snap.ProbeSignature != "sig-b" {
		t.Fatalf("ProbeSignature = %q", snap.ProbeSignature)
	}
	item := snap.Auths["a"]
	if !item.NextRunAt.IsZero() || item.Parked || item.ParkCode != "" || item.ParkReason != "" || item.LastWarning != "" {
		t.Fatalf("schedule/park fields were not reset: %+v", item)
	}
	if item.FirstSeenAt.IsZero() || item.LastSuccessAt.IsZero() || item.LastAttemptAt.IsZero() || item.LastStatusCode != 200 || item.ConsecutiveFailures != 2 {
		t.Fatalf("history was not preserved: %+v", item)
	}
	if !item.LeaseUntil.Equal(now.Add(5 * time.Minute)) {
		t.Fatalf("LeaseUntil = %s, want preserved lease", item.LeaseUntil)
	}
	if item.Quota == nil || item.Quota.UsedPercent == nil || *item.Quota.UsedPercent != 55 {
		t.Fatalf("Quota history lost: %+v", item.Quota)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("saved state is not JSON: %v", err)
	}
}

func TestStateStoreSnapshotIsolation(t *testing.T) {
	store, err := openStateStore(filepath.Join(t.TempDir(), "state.json"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	used := 10.0
	if err := store.Update(func(sf *stateFile) error {
		sf.Auths["a"] = &authState{AuthID: "a", Quota: &quotaRecord{UsedPercent: &used}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	snap := store.Snapshot()
	*snap.Auths["a"].Quota.UsedPercent = 99
	snap.Auths["new"] = &authState{AuthID: "new"}
	fresh := store.Snapshot()
	if got := *fresh.Auths["a"].Quota.UsedPercent; got != 10 {
		t.Fatalf("snapshot mutation leaked into store: %v", got)
	}
	if _, ok := fresh.Auths["new"]; ok {
		t.Fatal("snapshot map mutation leaked into store")
	}
}
