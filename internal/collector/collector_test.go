package collector

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/FlintyLemming/ai-usage-agent/internal/config"
)

func makeExecFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestResolutionOrderManagedPreferredOverNPX(t *testing.T) {
	dataDir := t.TempDir()
	managedBin := filepath.Join(dataDir, "versions", "tokscale-0.4.2", "bin", "tokscale")
	makeExecFile(t, managedBin)
	if err := os.Symlink("versions/tokscale-0.4.2", filepath.Join(dataDir, "tokscale-current")); err != nil {
		t.Fatal(err)
	}

	// Config with tokscale_bin == "npx" (legacy default) should still prefer managed tokscale.
	cfg := &config.Config{
		SourceID:     "m",
		InsightURL:   "http://localhost:8765",
		TokscaleBin:  "npx",
		TokscaleArgs: []string{"tokscale@latest", "graph"},
		LookbackDays: 90,
		DataDir:      dataDir,
	}

	var seenArgv []string
	var seenEnv []string
	res, err := Collect(context.Background(), cfg, Options{
		DataDir:           dataDir,
		GOOS:              "linux",
		TokscaleConfigDir: t.TempDir(),
		Now:               time.Date(2026, 7, 2, 15, 0, 0, 0, time.FixedZone("UTC+8", 8*3600)),
		Runner: func(ctx context.Context, argv []string, env []string) CommandResult {
			seenArgv = argv
			seenEnv = env
			return CommandResult{Stdout: []byte(`{"contributions":[]}`)}
		},
	})
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}
	if res.Source != "managed" {
		t.Errorf("expected managed source, got %q", res.Source)
	}
	if res.TokscaleVersion != "0.4.2" {
		t.Errorf("expected version 0.4.2, got %q", res.TokscaleVersion)
	}
	if len(seenArgv) != 4 || seenArgv[0] != managedBin || seenArgv[1] != "graph" || seenArgv[2] != "--since" || seenArgv[3] != "2026-04-03" {
		t.Errorf("unexpected argv: %v", seenArgv)
	}
	for _, kv := range seenEnv {
		if strings.HasPrefix(kv, "npm_config_yes=") {
			t.Errorf("did not expect npm_config_yes for managed binary")
		}
	}
}

func TestResolutionOrderWindowsPointerFile(t *testing.T) {
	dataDir := t.TempDir()
	managedBin := filepath.Join(dataDir, "versions", "tokscale-0.5.0", "bin", "tokscale.exe")
	makeExecFile(t, managedBin)
	if err := os.WriteFile(filepath.Join(dataDir, "tokscale-current.txt"), []byte("versions\\tokscale-0.5.0\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{SourceID: "w", InsightURL: "http://localhost:8765", LookbackDays: 30}
	argv, src, ver, err := ResolveInvocation(cfg, "2026-06-01", Options{DataDir: dataDir, GOOS: "windows"})
	if err != nil {
		t.Fatalf("ResolveInvocation: %v", err)
	}
	if src != "managed" || ver != "0.5.0" || argv[0] != managedBin {
		t.Fatalf("unexpected result: src=%q ver=%q argv=%v", src, ver, argv)
	}
}

func TestResolutionOrderCustomBinWinsOverManaged(t *testing.T) {
	dataDir := t.TempDir()
	managedBin := filepath.Join(dataDir, "versions", "tokscale-0.4.2", "bin", "tokscale")
	makeExecFile(t, managedBin)
	_ = os.Symlink("versions/tokscale-0.4.2", filepath.Join(dataDir, "tokscale-current"))

	customBin := filepath.Join(t.TempDir(), "custom-tokscale")
	makeExecFile(t, customBin)

	cfg := &config.Config{
		SourceID:        "m",
		InsightURL:      "http://localhost:8765",
		TokscaleBin:     customBin,
		TokscaleArgs:    []string{"graph", "--extra"},
		HasTokscaleArgs: true,
		LookbackDays:    90,
	}
	argv, src, _, err := ResolveInvocation(cfg, "2026-04-03", Options{DataDir: dataDir, GOOS: "linux"})
	if err != nil {
		t.Fatalf("ResolveInvocation: %v", err)
	}
	if src != "custom" || argv[0] != customBin || argv[1] != "graph" || argv[2] != "--extra" {
		t.Fatalf("unexpected custom invocation: src=%q argv=%v", src, argv)
	}
}

func TestFallbackNPXSetsNonInteractiveEnvAndPreservesTZ(t *testing.T) {
	fakeNPX := filepath.Join(t.TempDir(), "npx")
	makeExecFile(t, fakeNPX)
	t.Setenv("TZ", "America/Los_Angeles")

	cfg := &config.Config{SourceID: "m", InsightURL: "http://localhost:8765", LookbackDays: 90}
	var seenArgv, seenEnv []string
	res, err := Collect(context.Background(), cfg, Options{
		DataDir:           t.TempDir(),
		GOOS:              "linux",
		TokscaleConfigDir: t.TempDir(),
		LookPath: func(name string) (string, error) {
			if name == "npx" {
				return fakeNPX, nil
			}
			return "", errors.New("not found")
		},
		Runner: func(ctx context.Context, argv []string, env []string) CommandResult {
			seenArgv = argv
			seenEnv = env
			return CommandResult{Stdout: []byte(`{"meta":{"version":"0.4.0"},"contributions":[]}`)}
		},
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if res.Source != "npx" || res.TokscaleVersion != "0.4.0" {
		t.Errorf("unexpected res: %+v", res)
	}
	if seenArgv[0] != fakeNPX || seenArgv[1] != "tokscale@latest" || seenArgv[2] != "graph" {
		t.Errorf("unexpected argv: %v", seenArgv)
	}
	foundYes := false
	foundTZ := false
	for _, kv := range seenEnv {
		if kv == "npm_config_yes=true" {
			foundYes = true
		}
		if kv == "TZ=America/Los_Angeles" {
			foundTZ = true
		}
	}
	if !foundYes {
		t.Errorf("expected npm_config_yes=true in env")
	}
	if !foundTZ {
		t.Errorf("expected ambient TZ preserved")
	}
}

func TestCollectorErrorCodes(t *testing.T) {
	cfg := &config.Config{SourceID: "m", InsightURL: "http://localhost:8765", TokscaleBin: "nope-bin", LookbackDays: 90}
	_, err := Collect(context.Background(), cfg, Options{
		DataDir:  t.TempDir(),
		GOOS:     "linux",
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	})
	var ce *CollectorError
	if !errors.As(err, &ce) || ce.ExitCode != 3 {
		t.Fatalf("expected exit 3 for missing bin, got %v", err)
	}

	// Non-executable explicit path -> exit 3
	nonExec := filepath.Join(t.TempDir(), "tokscale")
	_ = os.WriteFile(nonExec, []byte("x"), 0o644)
	cfg.TokscaleBin = nonExec
	_, err = Collect(context.Background(), cfg, Options{DataDir: t.TempDir(), GOOS: "linux"})
	if !errors.As(err, &ce) || ce.ExitCode != 3 {
		t.Fatalf("expected exit 3 for non-exec bin, got %v", err)
	}

	// Make executable and test exit 4 (non-zero), exit 4 (timeout), exit 5 (bad json)
	_ = os.Chmod(nonExec, 0o755)
	tokCfgDir := t.TempDir()
	_, err = Collect(context.Background(), cfg, Options{
		DataDir:           t.TempDir(),
		GOOS:              "linux",
		TokscaleConfigDir: tokCfgDir,
		Runner: func(ctx context.Context, argv, env []string) CommandResult {
			return CommandResult{ExitCode: 1, Stderr: []byte("boom")}
		},
	})
	if !errors.As(err, &ce) || ce.ExitCode != 4 || !strings.Contains(ce.Message, "boom") {
		t.Fatalf("expected exit 4 with boom, got %v", err)
	}

	_, err = Collect(context.Background(), cfg, Options{
		DataDir:           t.TempDir(),
		GOOS:              "linux",
		TokscaleConfigDir: tokCfgDir,
		Runner: func(ctx context.Context, argv, env []string) CommandResult {
			return CommandResult{TimedOut: true, Err: context.DeadlineExceeded}
		},
	})
	if !errors.As(err, &ce) || ce.ExitCode != 4 || !strings.Contains(ce.Message, "timed out after 240 seconds") {
		t.Fatalf("expected exit 4 timeout, got %v", err)
	}

	_, err = Collect(context.Background(), cfg, Options{
		DataDir:           t.TempDir(),
		GOOS:              "linux",
		TokscaleConfigDir: tokCfgDir,
		Runner: func(ctx context.Context, argv, env []string) CommandResult {
			return CommandResult{Stdout: []byte("not json")}
		},
	})
	if !errors.As(err, &ce) || ce.ExitCode != 5 {
		t.Fatalf("expected exit 5 bad json, got %v", err)
	}
}

func TestSinceDateAndLocalTodayTimezone(t *testing.T) {
	// 2026-08-30 20:12 PDT (-07:00) == 2026-08-31 11:12+08:00 (Asia/Shanghai)
	pdt := time.FixedZone("PDT", -7*3600)
	nowPDT := time.Date(2026, 8, 30, 20, 12, 0, 0, pdt)
	if got := LocalToday(nowPDT); got != "2026-08-31" {
		t.Errorf("LocalToday(PDT) = %q, want 2026-08-31", got)
	}
	if got := SinceDate(0, nowPDT); got != "2026-08-31" {
		t.Errorf("SinceDate(0, PDT) = %q, want 2026-08-31", got)
	}
	if got := SinceDate(90, nowPDT); got != "2026-06-02" {
		t.Errorf("SinceDate(90, PDT) = %q, want 2026-06-02", got)
	}

	// 2026-12-08 00:30 JST (+09:00) == 2026-12-07 23:30+08:00 (Asia/Shanghai)
	jst := time.FixedZone("JST", 9*3600)
	nowJST := time.Date(2026, 12, 8, 0, 30, 0, 0, jst)
	if got := LocalToday(nowJST); got != "2026-12-07" {
		t.Errorf("LocalToday(JST) = %q, want 2026-12-07", got)
	}
	if got := SinceDate(0, nowJST); got != "2026-12-07" {
		t.Errorf("SinceDate(0, JST) = %q, want 2026-12-07", got)
	}
}

func TestCollectLocksTokscaleTimezoneBeforeRunning(t *testing.T) {
	t.Setenv("TOKSCALE_CONFIG_DIR", "")
	tokCfgDir := t.TempDir()
	settingsPath := filepath.Join(tokCfgDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"colorPalette":"green","scanner":{"bucketTimezone":"Asia/Tokyo"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeBin := filepath.Join(t.TempDir(), "tokscale")
	makeExecFile(t, fakeBin)
	cfg := &config.Config{
		SourceID:     "m",
		InsightURL:   "http://localhost:8765",
		TokscaleBin:  fakeBin,
		LookbackDays: 90,
	}

	runnerCalled := false
	_, err := Collect(context.Background(), cfg, Options{
		DataDir:           t.TempDir(),
		GOOS:              runtime.GOOS,
		TokscaleConfigDir: tokCfgDir,
		Now:               time.Date(2026, 12, 8, 0, 30, 0, 0, time.FixedZone("JST", 9*3600)),
		Runner: func(ctx context.Context, argv []string, env []string) CommandResult {
			runnerCalled = true
			raw, readErr := os.ReadFile(settingsPath)
			if readErr != nil {
				t.Fatalf("read settings.json inside runner: %v", readErr)
			}
			var doc map[string]any
			if unmarshalErr := json.Unmarshal(raw, &doc); unmarshalErr != nil {
				t.Fatalf("unmarshal settings.json inside runner: %v", unmarshalErr)
			}
			if doc["colorPalette"] != "green" {
				t.Errorf("colorPalette = %v, want green", doc["colorPalette"])
			}
			scanner := doc["scanner"].(map[string]any)
			if scanner["bucketTimezone"] != "Asia/Shanghai" {
				t.Errorf("bucketTimezone = %v, want Asia/Shanghai", scanner["bucketTimezone"])
			}
			for _, kv := range env {
				if strings.HasPrefix(kv, "TOKSCALE_CONFIG_DIR=") && kv != "TOKSCALE_CONFIG_DIR=" {
					t.Errorf("Collect must not inject TOKSCALE_CONFIG_DIR into subprocess env: %q", kv)
				}
			}
			return CommandResult{Stdout: []byte(`{"contributions":[]}`)}
		},
	})
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}
	if !runnerCalled {
		t.Fatalf("expected runner to be called")
	}
}

func TestCollectFailsAndDoesNotRunTokscaleOnCorruptSettings(t *testing.T) {
	tokCfgDir := t.TempDir()
	settingsPath := filepath.Join(tokCfgDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte("{invalid"), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeBin := filepath.Join(t.TempDir(), "tokscale")
	makeExecFile(t, fakeBin)
	cfg := &config.Config{
		SourceID:     "m",
		InsightURL:   "http://localhost:8765",
		TokscaleBin:  fakeBin,
		LookbackDays: 90,
	}

	_, err := Collect(context.Background(), cfg, Options{
		DataDir:           t.TempDir(),
		GOOS:              runtime.GOOS,
		TokscaleConfigDir: tokCfgDir,
		Runner: func(ctx context.Context, argv []string, env []string) CommandResult {
			t.Fatalf("runner must not be called when settings.json cannot be locked")
			return CommandResult{}
		},
	})
	var ce *CollectorError
	if !errors.As(err, &ce) || ce.ExitCode != 4 {
		t.Fatalf("expected CollectorError exit 4, got %v", err)
	}
	after, readErr := os.ReadFile(settingsPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(after) != "{invalid" {
		t.Fatalf("corrupt settings.json must not be overwritten, got %q", string(after))
	}
}

func TestResolveEventsInvocationArgs(t *testing.T) {
	customBin := filepath.Join(t.TempDir(), "custom-tokscale")
	makeExecFile(t, customBin)
	managedDataDir := t.TempDir()
	managedBin := filepath.Join(managedDataDir, "versions", "tokscale-0.6.0", "bin", "tokscale")
	makeExecFile(t, managedBin)
	if err := os.Symlink("versions/tokscale-0.6.0", filepath.Join(managedDataDir, "tokscale-current")); err != nil {
		t.Fatal(err)
	}
	fakeNPX := filepath.Join(t.TempDir(), "npx")
	makeExecFile(t, fakeNPX)

	cases := []struct {
		name     string
		cfg      *config.Config
		opts     Options
		since    string
		until    string
		wantArgv []string
		wantSrc  string
	}{
		{
			name:     "managed_with_since_and_until",
			cfg:      &config.Config{SourceID: "m", InsightURL: "http://x"},
			opts:     Options{DataDir: managedDataDir, GOOS: "linux"},
			since:    "2026-12-01",
			until:    "2026-12-07",
			wantArgv: []string{managedBin, "events", "--json", "--no-spinner", "--since", "2026-12-01", "--until", "2026-12-07"},
			wantSrc:  "managed",
		},
		{
			name:     "managed_without_until",
			cfg:      &config.Config{SourceID: "m", InsightURL: "http://x"},
			opts:     Options{DataDir: managedDataDir, GOOS: "linux"},
			since:    "2026-12-01",
			wantArgv: []string{managedBin, "events", "--json", "--no-spinner", "--since", "2026-12-01"},
			wantSrc:  "managed",
		},
		{
			name: "custom_bin_default_events_args",
			cfg: &config.Config{
				SourceID: "m", InsightURL: "http://x", TokscaleBin: customBin,
			},
			opts:     Options{DataDir: t.TempDir(), GOOS: "linux"},
			since:    "2026-01-01",
			until:    "2026-01-07",
			wantArgv: []string{customBin, "events", "--json", "--no-spinner", "--since", "2026-01-01", "--until", "2026-01-07"},
			wantSrc:  "custom",
		},
		{
			name: "custom_bin_with_tokscale_args_prefix",
			cfg: &config.Config{
				SourceID: "m", InsightURL: "http://x", TokscaleBin: customBin,
				TokscaleArgs: []string{"wrap", "--flag"}, HasTokscaleArgs: true,
			},
			opts:     Options{DataDir: t.TempDir(), GOOS: "linux"},
			since:    "2026-01-01",
			wantArgv: []string{customBin, "wrap", "--flag", "--since", "2026-01-01"},
			wantSrc:  "custom",
		},
		{
			name: "npx_fallback_events",
			cfg: &config.Config{
				SourceID: "m", InsightURL: "http://x", TokscaleBin: "npx",
				TokscaleArgs: []string{"tokscale@latest", "graph"},
			},
			opts: Options{
				DataDir: t.TempDir(), GOOS: "linux",
				LookPath: func(name string) (string, error) {
					if name == "npx" {
						return fakeNPX, nil
					}
					return "", errors.New("not found")
				},
			},
			since:    "2026-02-01",
			until:    "2026-02-07",
			wantArgv: []string{fakeNPX, "tokscale@latest", "events", "--json", "--no-spinner", "--since", "2026-02-01", "--until", "2026-02-07"},
			wantSrc:  "npx",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argv, src, _, err := ResolveEventsInvocation(tc.cfg, tc.since, tc.until, tc.opts)
			if err != nil {
				t.Fatalf("ResolveEventsInvocation: %v", err)
			}
			if src != tc.wantSrc {
				t.Errorf("source = %q, want %q", src, tc.wantSrc)
			}
			if strings.Join(argv, "|") != strings.Join(tc.wantArgv, "|") {
				t.Errorf("argv = %v, want %v", argv, tc.wantArgv)
			}
		})
	}
}

func TestCollectEventsParsesJSONAndVersion(t *testing.T) {
	dataDir := t.TempDir()
	managedBin := filepath.Join(dataDir, "versions", "tokscale-4.27.0", "bin", "tokscale")
	makeExecFile(t, managedBin)
	if err := os.Symlink("versions/tokscale-4.27.0", filepath.Join(dataDir, "tokscale-current")); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{SourceID: "m", InsightURL: "http://x", EventLookbackDays: 2, DataDir: dataDir}

	var seenArgv []string
	res, err := CollectEvents(context.Background(), cfg, Options{
		DataDir:           dataDir,
		GOOS:              "linux",
		TokscaleConfigDir: t.TempDir(),
		Now:               time.Date(2026, 12, 19, 10, 0, 0, 0, time.FixedZone("UTC+8", 8*3600)),
		Runner: func(ctx context.Context, argv, env []string) CommandResult {
			seenArgv = append([]string(nil), argv...)
			return CommandResult{Stdout: []byte(`{"events":[{"eventKey":"claude:sess:msg_1:req_1","timestamp":1797672797973,"date":"2026-12-19","client":"claude","model":"claude-opus-5-5","provider":"anthropic","sessionId":"sess","input":1004,"output":1204775,"cacheRead":96079021,"cacheWrite":2667838,"reasoning":0,"messageCount":1,"cost":57.91}],"processingTimeMs":152,"warnings":[]}`)}
		},
	})
	if err != nil {
		t.Fatalf("CollectEvents: %v", err)
	}
	if res.Source != "managed" || res.TokscaleVersion != "4.27.0" {
		t.Errorf("unexpected meta: %+v", res)
	}
	wantArgv := []string{managedBin, "events", "--json", "--no-spinner", "--since", "2026-12-17"}
	if strings.Join(seenArgv, "|") != strings.Join(wantArgv, "|") {
		t.Errorf("argv = %v, want %v", seenArgv, wantArgv)
	}
	if res.Document == nil || len(res.Document.Events) != 1 {
		t.Fatalf("unexpected document: %+v", res.Document)
	}
	ev := res.Document.Events[0]
	if ev.EventKey != "claude:sess:msg_1:req_1" || ev.Timestamp != 1797672797973 || ev.Date != "2026-12-19" ||
		ev.Client != "claude" || ev.Model != "claude-opus-5-5" || ev.Provider != "anthropic" || ev.SessionID != "sess" ||
		ev.Input != 1004 || ev.Output != 1204775 || ev.CacheRead != 96079021 || ev.CacheWrite != 2667838 ||
		ev.Reasoning != 0 || ev.MessageCount != 1 || ev.Cost != 57.91 {
		t.Errorf("unexpected event: %+v", ev)
	}
}

func TestCollectEventsToleratesMissingWarningsAndEmptyEvents(t *testing.T) {
	fakeBin := filepath.Join(t.TempDir(), "tokscale")
	makeExecFile(t, fakeBin)
	cfg := &config.Config{SourceID: "m", InsightURL: "http://x", TokscaleBin: fakeBin}
	for _, raw := range []string{`{"events":[]}`, `{"events":null,"warnings":null}`, `{"events":[]}`} {
		res, err := CollectEvents(context.Background(), cfg, Options{
			DataDir:           t.TempDir(),
			GOOS:              runtime.GOOS,
			TokscaleConfigDir: t.TempDir(),
			Since:             "2000-01-01",
			Runner: func(ctx context.Context, argv, env []string) CommandResult {
				return CommandResult{Stdout: []byte(raw)}
			},
		})
		if err != nil {
			t.Fatalf("CollectEvents(%s): %v", raw, err)
		}
		if res.Document == nil || res.Document.Events == nil || len(res.Document.Events) != 0 {
			t.Errorf("expected empty non-nil events for %s, got %+v", raw, res.Document)
		}
	}
}

func TestCollectEventsUnsupportedSubcommandDetection(t *testing.T) {
	fakeBin := filepath.Join(t.TempDir(), "tokscale")
	makeExecFile(t, fakeBin)
	cfg := &config.Config{SourceID: "m", InsightURL: "http://x", TokscaleBin: fakeBin, EventLookbackDays: 2}

	cases := []struct {
		name       string
		stderr     string
		exitCode   int
		wantUnsupp bool
	}{
		{"clap_unrecognized", "error: unrecognized subcommand 'events'\n\nUsage: tokscale <COMMAND>\n", 2, true},
		{"unexpected_argument", "error: unexpected argument 'events' found\n", 2, true},
		{"unknown_subcommand", "error: unknown subcommand events", 1, true},
		{"other_error", "error: database is locked", 1, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CollectEvents(context.Background(), cfg, Options{
				DataDir:           t.TempDir(),
				GOOS:              runtime.GOOS,
				TokscaleConfigDir: t.TempDir(),
				Runner: func(ctx context.Context, argv, env []string) CommandResult {
					return CommandResult{ExitCode: tc.exitCode, Stderr: []byte(tc.stderr)}
				},
			})
			if err == nil {
				t.Fatalf("expected error")
			}
			if got := errors.Is(err, ErrEventsUnsupported); got != tc.wantUnsupp {
				t.Fatalf("errors.Is(ErrEventsUnsupported) = %v, want %v (err=%v)", got, tc.wantUnsupp, err)
			}
			if !tc.wantUnsupp {
				var ce *CollectorError
				if !errors.As(err, &ce) || ce.ExitCode != 4 {
					t.Fatalf("expected CollectorError exit 4, got %v", err)
				}
			}
		})
	}
}

func TestCollectEventsInvalidJSONExit5(t *testing.T) {
	fakeBin := filepath.Join(t.TempDir(), "tokscale")
	makeExecFile(t, fakeBin)
	cfg := &config.Config{SourceID: "m", InsightURL: "http://x", TokscaleBin: fakeBin}
	_, err := CollectEvents(context.Background(), cfg, Options{
		DataDir:           t.TempDir(),
		GOOS:              runtime.GOOS,
		TokscaleConfigDir: t.TempDir(),
		Runner: func(ctx context.Context, argv, env []string) CommandResult {
			return CommandResult{Stdout: []byte("not json")}
		},
	})
	var ce *CollectorError
	if !errors.As(err, &ce) || ce.ExitCode != 5 {
		t.Fatalf("expected exit 5, got %v", err)
	}
}
