package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/FlintyLemming/ai-usage-agent/internal/paths"
)

const (
	DefaultLookbackDays          = 90
	DefaultEventLookbackDays     = 2
	DefaultRequestTimeoutSeconds = 30
)

// ConfigError indicates missing or invalid configuration (maps to exit code 2).
type ConfigError struct {
	Message  string
	ExitCode int
}

func (e *ConfigError) Error() string {
	return e.Message
}

func newConfigError(format string, args ...any) *ConfigError {
	return &ConfigError{
		Message:  fmt.Sprintf(format, args...),
		ExitCode: 2,
	}
}

// Config represents the agent's config.json.
type Config struct {
	SourceID              string   `json:"source_id"`
	InsightURL            string   `json:"insight_url"`
	AuthToken             *string  `json:"auth_token,omitempty"`
	ManifestURL           string   `json:"manifest_url,omitempty"`
	AutoUpdate            *bool    `json:"auto_update,omitempty"`
	TokscaleBin           string   `json:"tokscale_bin,omitempty"`
	TokscaleArgs          []string `json:"tokscale_args,omitempty"`
	LookbackDays          int      `json:"lookback_days"`
	EventLookbackDays     int      `json:"event_lookback_days,omitempty"`
	RequestTimeoutSeconds int      `json:"request_timeout_seconds"`
	DataDir               string   `json:"data_dir,omitempty"`

	// HasTokscaleArgs records whether tokscale_args was explicitly present in JSON.
	HasTokscaleArgs bool `json:"-"`
}

// ReportURL returns <insight_url>/api/usage/report without double slashes.
func (c *Config) ReportURL() string {
	return strings.TrimRight(c.InsightURL, "/") + "/api/usage/report"
}

// EventsURL returns <insight_url>/api/usage/events without double slashes.
func (c *Config) EventsURL() string {
	return strings.TrimRight(c.InsightURL, "/") + "/api/usage/events"
}

// ResolvedManifestURL returns manifest_url if set, else <insight_url>/api/agent/manifest.json.
func (c *Config) ResolvedManifestURL() string {
	if strings.TrimSpace(c.ManifestURL) != "" {
		return strings.TrimSpace(c.ManifestURL)
	}
	return strings.TrimRight(c.InsightURL, "/") + "/api/agent/manifest.json"
}

// AutoUpdateEnabled returns true unless auto_update is explicitly false.
func (c *Config) AutoUpdateEnabled() bool {
	if c.AutoUpdate == nil {
		return true
	}
	return *c.AutoUpdate
}

// ResolvedDataDir returns the configured data_dir or the platform default.
func (c *Config) ResolvedDataDir() string {
	return paths.DataDir(c.DataDir)
}

// BoolPtr returns a pointer to a bool value.
func BoolPtr(v bool) *bool { return &v }

// StringPtr returns a pointer to a string value.
func StringPtr(v string) *string { return &v }

// Load reads and validates config.json from path.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, newConfigError("config file not found: %s", path)
		}
		return nil, newConfigError("config: failed to read %s: %v", path, err)
	}
	return Parse(raw)
}

// Parse validates and parses config.json bytes.
func Parse(raw []byte) (*Config, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var top any
	if err := dec.Decode(&top); err != nil {
		return nil, newConfigError("config: invalid JSON: %v", err)
	}
	obj, ok := top.(map[string]any)
	if !ok || obj == nil {
		return nil, newConfigError("config: top-level must be an object")
	}

	sourceID, err := requireString(obj, "source_id")
	if err != nil {
		return nil, err
	}
	insightURL, err := requireString(obj, "insight_url")
	if err != nil {
		return nil, err
	}

	lookback, err := optionalPositiveInt(obj, "lookback_days", DefaultLookbackDays)
	if err != nil {
		return nil, err
	}
	eventLookback, err := optionalPositiveInt(obj, "event_lookback_days", DefaultEventLookbackDays)
	if err != nil {
		return nil, err
	}
	timeout, err := optionalPositiveInt(obj, "request_timeout_seconds", DefaultRequestTimeoutSeconds)
	if err != nil {
		return nil, err
	}

	authToken, err := optionalNullableString(obj, "auth_token")
	if err != nil {
		return nil, err
	}
	manifestURL, err := optionalString(obj, "manifest_url")
	if err != nil {
		return nil, err
	}
	tokscaleBin, err := optionalString(obj, "tokscale_bin")
	if err != nil {
		return nil, err
	}
	dataDir, err := optionalString(obj, "data_dir")
	if err != nil {
		return nil, err
	}

	autoUpdate, err := optionalBool(obj, "auto_update")
	if err != nil {
		return nil, err
	}
	if autoUpdate == nil {
		autoUpdate = BoolPtr(true)
	}

	tokscaleArgs, hasArgs, err := optionalStringSlice(obj, "tokscale_args")
	if err != nil {
		return nil, err
	}

	return &Config{
		SourceID:              sourceID,
		InsightURL:            insightURL,
		AuthToken:             authToken,
		ManifestURL:           manifestURL,
		AutoUpdate:            autoUpdate,
		TokscaleBin:           tokscaleBin,
		TokscaleArgs:          tokscaleArgs,
		LookbackDays:          lookback,
		EventLookbackDays:     eventLookback,
		RequestTimeoutSeconds: timeout,
		DataDir:               dataDir,
		HasTokscaleArgs:       hasArgs,
	}, nil
}

func requireString(obj map[string]any, key string) (string, error) {
	v, exists := obj[key]
	if !exists || v == nil {
		return "", newConfigError("config: missing required field '%s'", key)
	}
	s, ok := v.(string)
	if !ok {
		return "", newConfigError("config: field '%s' must be a string", key)
	}
	if s == "" {
		return "", newConfigError("config: missing required field '%s'", key)
	}
	return s, nil
}

func optionalString(obj map[string]any, key string) (string, error) {
	v, exists := obj[key]
	if !exists || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", newConfigError("config: field '%s' must be a string", key)
	}
	return s, nil
}

func optionalNullableString(obj map[string]any, key string) (*string, error) {
	v, exists := obj[key]
	if !exists || v == nil {
		return nil, nil
	}
	s, ok := v.(string)
	if !ok {
		return nil, newConfigError("config: field '%s' must be a string or null", key)
	}
	return &s, nil
}

func optionalBool(obj map[string]any, key string) (*bool, error) {
	v, exists := obj[key]
	if !exists || v == nil {
		return nil, nil
	}
	b, ok := v.(bool)
	if !ok {
		return nil, newConfigError("config: field '%s' must be a boolean", key)
	}
	return &b, nil
}

func optionalPositiveInt(obj map[string]any, key string, def int) (int, error) {
	v, exists := obj[key]
	if !exists || v == nil {
		return def, nil
	}
	num, ok := v.(json.Number)
	if !ok {
		return 0, newConfigError("config: '%s' must be a positive integer", key)
	}
	i64, err := num.Int64()
	if err != nil {
		return 0, newConfigError("config: '%s' must be a positive integer", key)
	}
	if i64 < 1 || i64 > math.MaxInt32 {
		return 0, newConfigError("config: '%s' must be a positive integer", key)
	}
	return int(i64), nil
}

func optionalStringSlice(obj map[string]any, key string) ([]string, bool, error) {
	v, exists := obj[key]
	if !exists || v == nil {
		return nil, false, nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, false, newConfigError("config: '%s' must be a list of strings", key)
	}
	out := make([]string, 0, len(arr))
	for _, elem := range arr {
		s, ok := elem.(string)
		if !ok {
			return nil, false, newConfigError("config: '%s' must be a list of strings", key)
		}
		out = append(out, s)
	}
	return out, true, nil
}

// Write atomically writes cfg to path with 0600 permissions.
func Write(path string, cfg *Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp config: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename config: %w", err)
	}
	cleanup = false
	_ = os.Chmod(path, 0o600)
	return nil
}

// WriteTemplate writes a starter config.json with source_id pre-filled as "<hostname>".
func WriteTemplate(path, hostname string) error {
	cfg := &Config{
		SourceID:              fmt.Sprintf("<%s>", hostname),
		InsightURL:            "http://127.0.0.1:8765",
		AutoUpdate:            BoolPtr(true),
		LookbackDays:          DefaultLookbackDays,
		EventLookbackDays:     DefaultEventLookbackDays,
		RequestTimeoutSeconds: DefaultRequestTimeoutSeconds,
	}
	return Write(path, cfg)
}
