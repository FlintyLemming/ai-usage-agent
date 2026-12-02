package state

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReadMissingReturnsDefaults(t *testing.T) {
	s := Read(t.TempDir())
	if s.LastRunAt != nil || s.LastResult != nil || s.LastError != nil ||
		s.ConsecutiveFailures != 0 || s.PointsSentLast != 0 || s.PendingCount != 0 {
		t.Fatalf("unexpected defaults: %+v", s)
	}
}

func TestUpdateMergesAndCountsPending(t *testing.T) {
	dir := t.TempDir()
	if _, err := SavePending(dir, map[string]any{"points": []any{}}); err != nil {
		t.Fatal(err)
	}
	ok := "ok"
	ts := "2026-07-02T14:00:00+08:00"
	s, err := Update(dir, func(st *State) {
		st.LastRunAt = &ts
		st.LastResult = &ok
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.LastResult == nil || *s.LastResult != "ok" || s.PendingCount != 1 {
		t.Fatalf("unexpected state: %+v", s)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, ".tmp-*"))
	if len(matches) != 0 {
		t.Errorf("leftover temp files: %v", matches)
	}
}

func TestPendingNewestWinsAndCorruptDiscarded(t *testing.T) {
	dir := t.TempDir()
	if _, err := SavePending(dir, map[string]string{"reported_at": "2026-07-01"}); err != nil {
		t.Fatal(err)
	}
	if _, err := SavePending(dir, map[string]string{"reported_at": "2026-07-02"}); err != nil {
		t.Fatal(err)
	}
	raw, err := LoadPending(dir)
	if err != nil || raw == nil {
		t.Fatalf("LoadPending failed: %v", err)
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["reported_at"] != "2026-07-02" {
		t.Errorf("reported_at = %q", m["reported_at"])
	}

	if err := DeletePending(dir); err != nil {
		t.Fatal(err)
	}
	if err := DeletePending(dir); err != nil {
		t.Fatal(err)
	}

	// Corrupt file discarded
	if err := os.WriteFile(PendingPath(dir), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err = LoadPending(dir)
	if err != nil || raw != nil {
		t.Fatalf("expected nil on corrupt pending, got %q err=%v", raw, err)
	}
	if _, err := os.Stat(PendingPath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected corrupt pending.json removed")
	}
}

func TestMigrateLegacyPending(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "pending")
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(legacy, "0000000010.json"), []byte(`{"reported_at":"old"}`), 0o600)
	_ = os.WriteFile(filepath.Join(legacy, "0000000099.json"), []byte(`{"reported_at":"new"}`), 0o600)

	raw, err := LoadPending(dir)
	if err != nil || raw == nil {
		t.Fatalf("LoadPending: %v", err)
	}
	var m map[string]string
	_ = json.Unmarshal(raw, &m)
	if m["reported_at"] != "new" {
		t.Errorf("expected newest legacy file, got %v", m)
	}
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected legacy pending/ dir removed")
	}
}

func TestUpdateLockNonBlocking(t *testing.T) {
	dir := t.TempDir()
	lock1, err := AcquireUpdateLock(dir)
	if err != nil {
		t.Fatalf("first lock failed: %v", err)
	}
	lock2, err := AcquireUpdateLock(dir)
	if !errors.Is(err, ErrUpdateLocked) {
		if lock2 != nil {
			_ = lock2.Release()
		}
		t.Fatalf("expected ErrUpdateLocked, got %v", err)
	}
	if err := lock1.Release(); err != nil {
		t.Fatalf("release failed: %v", err)
	}
	lock3, err := AcquireUpdateLock(dir)
	if err != nil {
		t.Fatalf("re-acquire after release failed: %v", err)
	}
	_ = lock3.Release()
}
