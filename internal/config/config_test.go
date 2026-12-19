package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/FlintyLemming/ai-usage-agent/internal/paths"
)

func writeRaw(t *testing.T, dir, content string) string {
	t.Helper()
	p := filepath.Join(dir, "config.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadValidConfig(t *testing.T) {
	dir := t.TempDir()
	p := writeRaw(t, dir, `{
		"source_id": "macbook-flinty",
		"source_label": "MacBook Pro",
		"insight_url": "http://127.0.0.1:8765/",
		"auth_token": "sekret",
		"tokscale_bin": "npx",
		"tokscale_args": ["tokscale@latest", "graph"],
		"lookback_days": 90,
		"event_lookback_days": 5,
		"request_timeout_seconds": 30,
		"future_field": "ignored"
	}`)

	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.SourceID != "macbook-flinty" {
		t.Errorf("SourceID = %q", cfg.SourceID)
	}
	if cfg.AuthToken == nil || *cfg.AuthToken != "sekret" {
		t.Errorf("AuthToken = %v", cfg.AuthToken)
	}
	if cfg.ReportURL() != "http://127.0.0.1:8765/api/usage/report" {
		t.Errorf("ReportURL = %q", cfg.ReportURL())
	}
	if cfg.EventsURL() != "http://127.0.0.1:8765/api/usage/events" {
		t.Errorf("EventsURL = %q", cfg.EventsURL())
	}
	if cfg.EventLookbackDays != 5 {
		t.Errorf("EventLookbackDays = %d, want 5", cfg.EventLookbackDays)
	}
	if cfg.ResolvedManifestURL() != "http://127.0.0.1:8765/api/agent/manifest.json" {
		t.Errorf("ResolvedManifestURL = %q", cfg.ResolvedManifestURL())
	}
	if !cfg.AutoUpdateEnabled() {
		t.Errorf("expected AutoUpdateEnabled true by default")
	}
	if !cfg.HasTokscaleArgs || len(cfg.TokscaleArgs) != 2 {
		t.Errorf("TokscaleArgs = %v (has=%v)", cfg.TokscaleArgs, cfg.HasTokscaleArgs)
	}
}

func TestLoadMinimalDefaults(t *testing.T) {
	dir := t.TempDir()
	p := writeRaw(t, dir, `{"source_id": "x", "insight_url": "http://localhost:8765"}`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.LookbackDays != 90 || cfg.RequestTimeoutSeconds != 30 || cfg.EventLookbackDays != 2 {
		t.Errorf("unexpected defaults: lookback=%d event_lookback=%d timeout=%d", cfg.LookbackDays, cfg.EventLookbackDays, cfg.RequestTimeoutSeconds)
	}
	if !cfg.AutoUpdateEnabled() {
		t.Errorf("expected default auto_update=true")
	}
	if cfg.HasTokscaleArgs {
		t.Errorf("expected HasTokscaleArgs=false")
	}
}

func TestLoadAutoUpdateFalseAndCustomManifest(t *testing.T) {
	dir := t.TempDir()
	p := writeRaw(t, dir, `{
		"source_id": "x",
		"insight_url": "http://localhost:8765",
		"manifest_url": "https://mirror.internal/manifest.json",
		"auto_update": false,
		"data_dir": "/custom/data"
	}`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.AutoUpdateEnabled() {
		t.Errorf("expected auto_update=false")
	}
	if cfg.ResolvedManifestURL() != "https://mirror.internal/manifest.json" {
		t.Errorf("ManifestURL = %q", cfg.ResolvedManifestURL())
	}
	if cfg.ResolvedDataDir() != "/custom/data" {
		t.Errorf("DataDir = %q", cfg.ResolvedDataDir())
	}
}

func TestLoadValidationErrorsExit2(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"missing_source_id", `{"insight_url":"http://x"}`, "source_id"},
		{"empty_source_id", `{"source_id":"","insight_url":"http://x"}`, "source_id"},
		{"missing_insight_url", `{"source_id":"a"}`, "insight_url"},
		{"bad_json", `{nope`, "invalid JSON"},
		{"not_object", `[1,2,3]`, "object"},
		{"bad_lookback_zero", `{"source_id":"a","insight_url":"http://x","lookback_days":0}`, "lookback_days"},
		{"bad_lookback_float", `{"source_id":"a","insight_url":"http://x","lookback_days":1.5}`, "lookback_days"},
		{"bad_event_lookback_zero", `{"source_id":"a","insight_url":"http://x","event_lookback_days":0}`, "event_lookback_days"},
		{"bad_event_lookback_negative", `{"source_id":"a","insight_url":"http://x","event_lookback_days":-3}`, "event_lookback_days"},
		{"bad_event_lookback_float", `{"source_id":"a","insight_url":"http://x","event_lookback_days":1.5}`, "event_lookback_days"},
		{"bad_event_lookback_string", `{"source_id":"a","insight_url":"http://x","event_lookback_days":"2"}`, "event_lookback_days"},
		{"bad_timeout", `{"source_id":"a","insight_url":"http://x","request_timeout_seconds":-1}`, "request_timeout_seconds"},
		{"bad_tokscale_args", `{"source_id":"a","insight_url":"http://x","tokscale_args":[1,2]}`, "tokscale_args"},
		{"bad_auto_update", `{"source_id":"a","insight_url":"http://x","auto_update":"yes"}`, "auto_update"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.raw))
			if err == nil {
				t.Fatalf("expected error")
			}
			var ce *ConfigError
			if !errors.As(err, &ce) || ce.ExitCode != 2 {
				t.Fatalf("expected ConfigError(2), got %T %v", err, err)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestMissingFileExits2(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "does-not-exist.json"))
	var ce *ConfigError
	if !errors.As(err, &ce) || ce.ExitCode != 2 {
		t.Fatalf("expected ConfigError(2), got %v", err)
	}
}

func TestWriteTemplateAndPermissions(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "config.json")
	if err := WriteTemplate(p, "macbook-flinty"); err != nil {
		t.Fatalf("WriteTemplate: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("expected 0600 perms, got %o", perm)
		}
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load written template: %v", err)
	}
	if cfg.SourceID != "<macbook-flinty>" {
		t.Errorf("SourceID = %q", cfg.SourceID)
	}
	if cfg.InsightURL != "http://127.0.0.1:8765" {
		t.Errorf("InsightURL = %q", cfg.InsightURL)
	}
}

func TestXDGPaths(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "cfg"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "st"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "dat"))
	t.Setenv("LOCALAPPDATA", filepath.Join(dir, "localapp"))

	if got := paths.ConfigPath(); got != filepath.Join(dir, "cfg", "ai-usage-reporter", "config.json") {
		t.Errorf("ConfigPath = %q", got)
	}
	if got := paths.StateDir(); got != filepath.Join(dir, "st", "ai-usage-reporter") {
		t.Errorf("StateDir = %q", got)
	}
	if got := paths.DataDirForOS("linux", ""); got != filepath.Join(dir, "dat", "ai-usage-reporter") {
		t.Errorf("DataDir linux = %q", got)
	}
	if got := paths.DataDirForOS("windows", ""); got != filepath.Join(dir, "localapp", "ai-usage-reporter") {
		t.Errorf("DataDir windows = %q", got)
	}
}
