package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FlintyLemming/ai-usage-agent/internal/collector"
	"github.com/FlintyLemming/ai-usage-agent/internal/config"
	"github.com/FlintyLemming/ai-usage-agent/internal/installer"
	"github.com/FlintyLemming/ai-usage-agent/internal/mapper"
	"github.com/FlintyLemming/ai-usage-agent/internal/state"
	"github.com/FlintyLemming/ai-usage-agent/internal/updater"
	"github.com/FlintyLemming/ai-usage-agent/internal/uploader"
	"github.com/FlintyLemming/ai-usage-agent/internal/version"
)

// eventsUnsupported makes App fall back to the legacy graph/report flow in tests
// that stub only Collect/Upload.
func eventsUnsupported(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.EventsResult, error) {
	return nil, &collector.EventsUnsupportedError{Message: "events unsupported", ExitCode: 4}
}

func writeTestCfg(t *testing.T, dir string, extra string) string {
	t.Helper()
	p := filepath.Join(dir, "config.json")
	body := `{"source_id":"mac","insight_url":"http://127.0.0.1:8765"` + extra + `}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConfigFlagBeforeAndAfterSubcommand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfgPath := writeTestCfg(t, dir, "")

	for _, argv := range [][]string{
		{"--config", cfgPath, "run"},
		{"run", "--config", cfgPath},
	} {
		var out, errBuf bytes.Buffer
		app := &App{
			Stdout:        &out,
			Stderr:        &errBuf,
			Now:           func() time.Time { return time.Date(2026, 8, 30, 20, 12, 0, 0, time.FixedZone("PDT", -7*3600)) },
			CollectEvents: eventsUnsupported,
			Collect: func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.CollectResult, error) {
				return &collector.CollectResult{
					Document: &mapper.TokscaleDocument{
						Contributions: []mapper.TokscaleContribution{{
							Date: "2026-08-30",
							Clients: []mapper.TokscaleClient{{
								ModelID: "glm-5.2",
								Tokens:  &mapper.TokscaleTokens{Input: 10, Output: 5},
							}},
						}},
					},
					TokscaleVersion: "0.4.0",
				}, nil
			},
			Upload: func(ctx context.Context, cfg *config.Config, points []mapper.Point, reportedAt, stateDir string, meta uploader.AgentMeta, poster uploader.Poster) (*uploader.UploadResult, error) {
				// 2026-08-30 20:12 PDT (-07:00) == 2026-08-31 11:12+08:00 (Asia/Shanghai)
				if reportedAt != "2026-08-31" {
					t.Errorf("expected Asia/Shanghai day 2026-08-31, got %q", reportedAt)
				}
				return &uploader.UploadResult{PointsSent: len(points)}, nil
			},
		}
		if code := app.Run(context.Background(), argv); code != 0 {
			t.Fatalf("argv=%v returned %d (stderr=%s)", argv, code, errBuf.String())
		}
	}

	st := state.Read(filepath.Join(dir, "state", "ai-usage-reporter"))
	if st.LastResult == nil || *st.LastResult != "ok" || st.PointsSentLast != 1 || st.ConsecutiveFailures != 0 {
		t.Fatalf("unexpected state: %+v", st)
	}
}

func TestAutoUpdateAfterUploadNeverFailsRunExitCode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfgPath := writeTestCfg(t, dir, "")

	updateCalled := false
	var out, errBuf bytes.Buffer
	app := &App{
		Stdout:        &out,
		Stderr:        &errBuf,
		Now:           func() time.Time { return time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC) },
		CollectEvents: eventsUnsupported,
		Collect: func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.CollectResult, error) {
			return &collector.CollectResult{Document: &mapper.TokscaleDocument{}, TokscaleVersion: "0.4.0"}, nil
		},
		Upload: func(ctx context.Context, cfg *config.Config, points []mapper.Point, reportedAt, stateDir string, meta uploader.AgentMeta, poster uploader.Poster) (*uploader.UploadResult, error) {
			return &uploader.UploadResult{
				PointsSent: 0,
				Update: &uploader.UpdateHint{
					AgentVersion: "9.9.9",
					ManifestURL:  "http://127.0.0.1:8765/api/agent/manifest.json",
				},
			}, nil
		},
		Update: func(ctx context.Context, opts updater.Options) (*updater.Result, error) {
			updateCalled = true
			return nil, errors.New("network blip during update")
		},
	}

	code := app.Run(context.Background(), []string{"run", "--config", cfgPath})
	if code != 0 {
		t.Fatalf("expected run exit 0 even when auto-update fails, got %d", code)
	}
	if !updateCalled {
		t.Fatalf("expected auto-update to be attempted")
	}
	st := state.Read(filepath.Join(dir, "state", "ai-usage-reporter"))
	if st.UpdateConsecutiveFailures != 1 || st.NextUpdateAllowedAt == "" {
		t.Errorf("expected update backoff recorded: %+v", st)
	}

	// Second run within backoff window should NOT attempt update again.
	updateCalled = false
	code = app.Run(context.Background(), []string{"run", "--config", cfgPath})
	if code != 0 || updateCalled {
		t.Fatalf("expected backoff to defer second update attempt (code=%d called=%v)", code, updateCalled)
	}
}

func TestVersionAndStatusAndErrorExitCodes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "cfg"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))

	var out, errBuf bytes.Buffer
	app := &App{Stdout: &out, Stderr: &errBuf}

	// --version and version
	if code := app.Run(context.Background(), []string{"--version"}); code != 0 {
		t.Fatalf("--version exit %d", code)
	}
	if !strings.Contains(out.String(), version.String()) {
		t.Errorf("unexpected --version output: %q", out.String())
	}

	out.Reset()
	if code := app.Run(context.Background(), []string{"version"}); code != 0 {
		t.Fatalf("version exit %d", code)
	}
	if !strings.Contains(out.String(), "ai-usage-reporter ") {
		t.Errorf("unexpected version output: %q", out.String())
	}

	// status without config exits 0
	out.Reset()
	if code := app.Run(context.Background(), []string{"status"}); code != 0 {
		t.Fatalf("status exit %d", code)
	}
	for _, field := range []string{"agent_version:", "agent_platform:", "tokscale_path:", "last_result:"} {
		if !strings.Contains(out.String(), field) {
			t.Errorf("status missing %q:\n%s", field, out.String())
		}
	}

	// run without config exits 2
	if code := app.Run(context.Background(), []string{"run"}); code != 2 {
		t.Fatalf("expected exit 2 when config missing, got %d", code)
	}

	// collector error -> exit 3
	cfgPath := writeTestCfg(t, dir, "")
	app.CollectEvents = eventsUnsupported
	app.Collect = func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.CollectResult, error) {
		return nil, &collector.CollectorError{Message: "bin gone", ExitCode: 3}
	}
	if code := app.Run(context.Background(), []string{"run", "--config", cfgPath}); code != 3 {
		t.Fatalf("expected exit 3, got %d", code)
	}

	// uploader error -> exit 6
	app.Collect = func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.CollectResult, error) {
		return &collector.CollectResult{Document: &mapper.TokscaleDocument{}}, nil
	}
	app.Upload = func(ctx context.Context, cfg *config.Config, points []mapper.Point, reportedAt, stateDir string, meta uploader.AgentMeta, poster uploader.Poster) (*uploader.UploadResult, error) {
		return nil, &uploader.UploaderError{Message: "offline", ExitCode: 6}
	}
	if code := app.Run(context.Background(), []string{"run", "--config", cfgPath}); code != 6 {
		t.Fatalf("expected exit 6, got %d", code)
	}
}

func TestInstallActivateInitialRunNonFatalWarning(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	cfgPath := writeTestCfg(t, dir, "")

	var out, errBuf bytes.Buffer
	app := &App{
		Stdout:        &out,
		Stderr:        &errBuf,
		CollectEvents: eventsUnsupported,
		Install: func(ctx context.Context, opts installer.InstallOptions) (*installer.InstallResult, error) {
			return &installer.InstallResult{ConfigPath: opts.ConfigPath, Activated: opts.Activate}, nil
		},
		Collect: func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.CollectResult, error) {
			return nil, &collector.CollectorError{Message: "no data yet", ExitCode: 4}
		},
	}

	code := app.Run(context.Background(), []string{"install", "--config", cfgPath, "--activate"})
	if code != 0 {
		t.Fatalf("install --activate should remain exit 0 on initial run warning, got %d", code)
	}
	if !strings.Contains(errBuf.String(), "non-fatal") {
		t.Errorf("expected non-fatal warning in stderr, got %q", errBuf.String())
	}

	// --skip-initial-run skips collect altogether
	errBuf.Reset()
	code = app.Run(context.Background(), []string{"install", "--config", cfgPath, "--activate", "--skip-initial-run"})
	if code != 0 || strings.Contains(errBuf.String(), "non-fatal") {
		t.Fatalf("expected --skip-initial-run to skip initial run (code=%d stderr=%q)", code, errBuf.String())
	}
}

func TestUpdateFlagsMutualExclusionAndCheck(t *testing.T) {
	var out, errBuf bytes.Buffer
	app := &App{
		Stdout: &out,
		Stderr: &errBuf,
		Update: func(ctx context.Context, opts updater.Options) (*updater.Result, error) {
			return &updater.Result{
				ManifestURL: opts.ManifestURL,
				Platform:    "linux-amd64",
				Agent:       updater.ComponentResult{CurrentVersion: "1.0.0", TargetVersion: "1.1.0", UpdateNeeded: true},
				Tokscale:    updater.ComponentResult{CurrentVersion: "0.4.0", TargetVersion: "0.4.0", UpdateNeeded: false},
			}, nil
		},
	}

	if code := app.Run(context.Background(), []string{"update", "--agent-only", "--tokscale-only", "--manifest-url", "http://x/m.json"}); code != 2 {
		t.Fatalf("expected exit 2 for mutually exclusive flags, got %d", code)
	}

	if code := app.Run(context.Background(), []string{"update", "--check", "--manifest-url", "http://x/m.json"}); code != 0 {
		t.Fatalf("expected exit 0 for update --check, got %d (stderr=%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "update_needed=true") {
		t.Errorf("unexpected update --check output:\n%s", out.String())
	}
}

func TestAutoUpdateSkipsManagedTokscaleWhenCustomTokscaleBinConfigured(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfgPath := writeTestCfg(t, dir, `,"tokscale_bin":"/usr/local/bin/custom-tokscale"`)

	// Case 1: Only tokscale_version differs -> Update must NOT be called at all.
	updateCalled := false
	var out, errBuf bytes.Buffer
	app := &App{
		Stdout:        &out,
		Stderr:        &errBuf,
		Now:           func() time.Time { return time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC) },
		CollectEvents: eventsUnsupported,
		Collect: func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.CollectResult, error) {
			return &collector.CollectResult{
				Document:        &mapper.TokscaleDocument{},
				TokscaleVersion: "0.1.0",
				Source:          "custom",
			}, nil
		},
		Upload: func(ctx context.Context, cfg *config.Config, points []mapper.Point, reportedAt, stateDir string, meta uploader.AgentMeta, poster uploader.Poster) (*uploader.UploadResult, error) {
			return &uploader.UploadResult{
				PointsSent: 0,
				Update: &uploader.UpdateHint{
					AgentVersion:    version.Version,
					TokscaleVersion: "0.9.9",
				},
			}, nil
		},
		Update: func(ctx context.Context, opts updater.Options) (*updater.Result, error) {
			updateCalled = true
			return &updater.Result{}, nil
		},
	}

	if code := app.Run(context.Background(), []string{"run", "--config", cfgPath}); code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
	if updateCalled {
		t.Fatalf("expected Update NOT to be called when only tokscale_version differs under custom tokscale_bin")
	}

	// Case 2: Both agent_version and tokscale_version differ -> Update IS called with AgentOnly: true.
	var gotOpts updater.Options
	app.Upload = func(ctx context.Context, cfg *config.Config, points []mapper.Point, reportedAt, stateDir string, meta uploader.AgentMeta, poster uploader.Poster) (*uploader.UploadResult, error) {
		return &uploader.UploadResult{
			PointsSent: 0,
			Update: &uploader.UpdateHint{
				AgentVersion:    "9.9.9",
				TokscaleVersion: "0.9.9",
			},
		}, nil
	}
	app.Update = func(ctx context.Context, opts updater.Options) (*updater.Result, error) {
		updateCalled = true
		gotOpts = opts
		return &updater.Result{Agent: updater.ComponentResult{Updated: true, TargetVersion: "9.9.9"}}, nil
	}

	if code := app.Run(context.Background(), []string{"run", "--config", cfgPath}); code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
	if !updateCalled {
		t.Fatalf("expected Update to be called for agent update")
	}
	if !gotOpts.AgentOnly {
		t.Fatalf("expected AgentOnly=true when custom tokscale_bin is configured")
	}
}
