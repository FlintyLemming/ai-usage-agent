package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// State mirrors state.json in the XDG state directory.
type State struct {
	LastRunAt           *string `json:"last_run_at"`
	LastResult          *string `json:"last_result"`
	LastError           *string `json:"last_error"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	PointsSentLast      int     `json:"points_sent_last"`
	EventsSentLast      int     `json:"events_sent_last"`
	PendingCount        int     `json:"pending_count"`

	// Rollback & verification tracking for self-updates.
	PendingVerifyVersion  string `json:"pending_verify_version,omitempty"`
	PendingVerifyFailures int    `json:"pending_verify_failures,omitempty"`
	PreviousAgentVersion  string `json:"previous_agent_version,omitempty"`

	// Auto-update backoff & diagnostics.
	LastUpdateAttemptAt       string `json:"last_update_attempt_at,omitempty"`
	LastUpdateError           string `json:"last_update_error,omitempty"`
	UpdateConsecutiveFailures int    `json:"update_consecutive_failures,omitempty"`
	NextUpdateAllowedAt       string `json:"next_update_allowed_at,omitempty"`

	// Scheduler unit schema version for idempotent refreshes.
	UnitSchemaVersion int `json:"unit_schema_version,omitempty"`
}

// PendingPath returns <stateDir>/pending.json.
func PendingPath(stateDir string) string {
	return filepath.Join(stateDir, "pending.json")
}

// StatePath returns <stateDir>/state.json.
func StatePath(stateDir string) string {
	return filepath.Join(stateDir, "state.json")
}

// Read loads state.json from stateDir, returning defaults if missing or corrupt.
func Read(stateDir string) State {
	s := State{}
	raw, err := os.ReadFile(StatePath(stateDir))
	if err == nil {
		_ = json.Unmarshal(raw, &s)
	}
	if HasPending(stateDir) {
		s.PendingCount = 1
	} else {
		s.PendingCount = 0
	}
	return s
}

// Write atomically persists state.json in stateDir.
func Write(stateDir string, s State) (State, error) {
	if HasPending(stateDir) {
		s.PendingCount = 1
	} else {
		s.PendingCount = 0
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return s, fmt.Errorf("marshal state: %w", err)
	}
	data = append(data, '\n')
	if err := atomicWriteFile(StatePath(stateDir), data, 0o600); err != nil {
		return s, err
	}
	return s, nil
}

// Update reads current state, applies mutate, and atomically writes it back.
func Update(stateDir string, mutate func(*State)) (State, error) {
	s := Read(stateDir)
	mutate(&s)
	return Write(stateDir, s)
}

// SavePending atomically writes the latest failed payload to pending.json.
func SavePending(stateDir string, payload any) (string, error) {
	var data []byte
	var err error
	switch v := payload.(type) {
	case []byte:
		data = v
	case json.RawMessage:
		data = v
	default:
		data, err = json.Marshal(payload)
		if err != nil {
			return "", fmt.Errorf("marshal pending payload: %w", err)
		}
	}
	p := PendingPath(stateDir)
	if err := atomicWriteFile(p, data, 0o600); err != nil {
		return "", err
	}
	return p, nil
}

// LoadPending returns a queued report ready to upload, or nil if none is available.
// Migrates legacy pending/*.json directory first and discards corrupt files.
func LoadPending(stateDir string) (json.RawMessage, error) {
	MigrateLegacyPending(stateDir)
	p := PendingPath(stateDir)
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		_ = DeletePending(stateDir)
		return nil, nil
	}
	// Older agents saved the device's display name alongside the usage data.
	if _, exists := fields["source_label"]; exists {
		delete(fields, "source_label")
		return json.Marshal(fields)
	}
	return json.RawMessage(raw), nil
}

// DeletePending removes pending.json idempotently.
func DeletePending(stateDir string) error {
	err := os.Remove(PendingPath(stateDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// HasPending reports whether pending.json or any legacy pending/*.json file exists.
func HasPending(stateDir string) bool {
	if _, err := os.Stat(PendingPath(stateDir)); err == nil {
		return true
	}
	return len(legacyPendingFiles(stateDir)) > 0
}

func legacyPendingFiles(stateDir string) []string {
	dir := filepath.Join(stateDir, "pending")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(files)
	return files
}

// MigrateLegacyPending collapses old pending/<ts>.json files into pending.json (newest wins).
func MigrateLegacyPending(stateDir string) {
	legacy := legacyPendingFiles(stateDir)
	if len(legacy) > 0 {
		if _, err := os.Stat(PendingPath(stateDir)); errors.Is(err, os.ErrNotExist) {
			if raw, err := os.ReadFile(legacy[len(legacy)-1]); err == nil {
				_ = atomicWriteFile(PendingPath(stateDir), raw, 0o600)
			}
		}
	}
	dir := filepath.Join(stateDir, "pending")
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		_ = os.RemoveAll(dir)
	}
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
