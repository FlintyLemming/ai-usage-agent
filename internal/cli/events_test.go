package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/FlintyLemming/ai-usage-agent/internal/collector"
	"github.com/FlintyLemming/ai-usage-agent/internal/config"
	"github.com/FlintyLemming/ai-usage-agent/internal/mapper"
	"github.com/FlintyLemming/ai-usage-agent/internal/state"
	"github.com/FlintyLemming/ai-usage-agent/internal/updater"
	"github.com/FlintyLemming/ai-usage-agent/internal/uploader"
)

func quoteJSON(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func sampleEvent(i int, date string) collector.Event {
	return collector.Event{
		EventKey:     "claude:sess:msg:" + date + ":" + string(rune('a'+i)),
		Timestamp:    1797672797973 + int64(i),
		Date:         date,
		Client:       "claude",
		Model:        "claude-opus-5-5",
		Provider:     "anthropic",
		SessionID:    "sess",
		Input:        100,
		Output:       200,
		CacheRead:    300,
		CacheWrite:   400,
		MessageCount: 1,
		Cost:         1.5,
	}
}

func TestRunUsesEventsPathAndUpdatesState(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfgPath := writeTestCfg(t, dir, `,"event_lookback_days":3`)

	var out, errBuf bytes.Buffer
	var gotCollectOpts collector.Options
	var gotUploadEvents []collector.Event
	var gotUploadOpts uploader.EventsUploadOptions
	legacyCalled := false
	updateCalled := false
	app := &App{
		Stdout: &out,
		Stderr: &errBuf,
		Now:    func() time.Time { return time.Date(2026, 12, 19, 10, 0, 0, 0, time.FixedZone("UTC+8", 8*3600)) },
		CollectEvents: func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.EventsResult, error) {
			gotCollectOpts = opts
			return &collector.EventsResult{
				Document: &collector.EventsDocument{Events: []collector.Event{
					sampleEvent(0, "2026-12-19"), sampleEvent(1, "2026-12-18"), sampleEvent(2, "2026-12-17"),
				}},
				TokscaleVersion: "4.27.0",
				Source:          "managed",
			}, nil
		},
		Collect: func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.CollectResult, error) {
			legacyCalled = true
			return &collector.CollectResult{Document: &mapper.TokscaleDocument{}}, nil
		},
		UploadEvents: func(ctx context.Context, cfg *config.Config, events []collector.Event, opts uploader.EventsUploadOptions, meta uploader.AgentMeta, poster uploader.Poster) (*uploader.EventsUploadResult, error) {
			gotUploadEvents = events
			gotUploadOpts = opts
			if meta.TokscaleVersion != "4.27.0" {
				t.Errorf("meta.TokscaleVersion = %q", meta.TokscaleVersion)
			}
			return &uploader.EventsUploadResult{
				EventsSent: len(events), Received: len(events), Inserted: 2, Updated: 0, Unchanged: 1,
				Update: &uploader.UpdateHint{AgentVersion: "9.9.9", ManifestURL: "http://x/m.json"},
			}, nil
		},
		Update: func(ctx context.Context, opts updater.Options) (*updater.Result, error) {
			updateCalled = true
			return &updater.Result{}, nil
		},
	}

	if code := app.Run(context.Background(), []string{"run", "--config", cfgPath}); code != 0 {
		t.Fatalf("exit %d (stderr=%s)", code, errBuf.String())
	}
	if legacyCalled {
		t.Errorf("legacy Collect must not be called when events path succeeds")
	}
	if gotUploadOpts.DryRun {
		t.Errorf("run must upload non-dry")
	}
	if len(gotUploadEvents) != 3 {
		t.Errorf("events uploaded = %d, want 3", len(gotUploadEvents))
	}
	if gotCollectOpts.Since != "" || gotCollectOpts.Until != "" {
		t.Errorf("run should let CollectEvents derive the window from event_lookback_days, got %+v", gotCollectOpts)
	}
	if !strings.Contains(errBuf.String(), "INFO reporter: sent 3 events (inserted 2, updated 0, unchanged 1)") {
		t.Errorf("missing events log line: %q", errBuf.String())
	}
	if !updateCalled {
		t.Errorf("expected auto-update from events response update hint")
	}
	st := state.Read(filepath.Join(dir, "state", "ai-usage-reporter"))
	if st.LastResult == nil || *st.LastResult != "ok" || st.EventsSentLast != 3 || st.PointsSentLast != 0 || st.ConsecutiveFailures != 0 {
		t.Fatalf("unexpected state: %+v", st)
	}
}

func TestRunFallsBackToLegacyWhenEventsUnsupported(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake tokscale is unix-only")
	}
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	t.Setenv("TOKSCALE_CONFIG_DIR", filepath.Join(dir, "tokscale-cfg"))

	// Fake tokscale that rejects the events subcommand like clap does.
	fakeBin := filepath.Join(dir, "tokscale")
	script := "#!/bin/sh\necho \"error: unrecognized subcommand 'events'\" >&2\nexit 2\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := writeTestCfg(t, dir, `,"tokscale_bin":`+quoteJSON(fakeBin))

	legacyCollectCalled := false
	var out, errBuf bytes.Buffer
	app := &App{
		Stdout: &out,
		Stderr: &errBuf,
		Now:    func() time.Time { return time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC) },
		// CollectEvents nil: uses the real collector.CollectEvents against the fake tokscale.
		Collect: func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.CollectResult, error) {
			legacyCollectCalled = true
			return &collector.CollectResult{
				Document: &mapper.TokscaleDocument{Contributions: []mapper.TokscaleContribution{{
					Date:    "2026-12-19",
					Clients: []mapper.TokscaleClient{{ModelID: "glm-5.2", Tokens: &mapper.TokscaleTokens{Input: 10}}},
				}}},
				TokscaleVersion: "0.4.0",
				Source:          "custom",
			}, nil
		},
		UploadEvents: func(ctx context.Context, cfg *config.Config, events []collector.Event, opts uploader.EventsUploadOptions, meta uploader.AgentMeta, poster uploader.Poster) (*uploader.EventsUploadResult, error) {
			t.Fatalf("UploadEvents must not be called when events subcommand is unsupported")
			return nil, nil
		},
		Upload: func(ctx context.Context, cfg *config.Config, points []mapper.Point, reportedAt, stateDir string, meta uploader.AgentMeta, poster uploader.Poster) (*uploader.UploadResult, error) {
			return &uploader.UploadResult{PointsSent: len(points)}, nil
		},
	}

	if code := app.Run(context.Background(), []string{"run", "--config", cfgPath}); code != 0 {
		t.Fatalf("exit %d (stderr=%s)", code, errBuf.String())
	}
	if !legacyCollectCalled {
		t.Fatalf("expected legacy graph collection fallback")
	}
	if !strings.Contains(errBuf.String(), "WARN reporter: tokscale events subcommand unavailable") {
		t.Errorf("expected fallback WARN, got %q", errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "INFO reporter: sent 1 points") {
		t.Errorf("expected legacy success line, got %q", errBuf.String())
	}
	st := state.Read(filepath.Join(dir, "state", "ai-usage-reporter"))
	if st.LastResult == nil || *st.LastResult != "ok" || st.PointsSentLast != 1 || st.EventsSentLast != 0 {
		t.Fatalf("unexpected state: %+v", st)
	}
}

func TestRunFallsBackToLegacyWhenEventsEndpoint404(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfgPath := writeTestCfg(t, dir, "")

	legacyUploadCalled := false
	var out, errBuf bytes.Buffer
	app := &App{
		Stdout: &out,
		Stderr: &errBuf,
		Now:    func() time.Time { return time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC) },
		CollectEvents: func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.EventsResult, error) {
			return &collector.EventsResult{
				Document:        &collector.EventsDocument{Events: []collector.Event{sampleEvent(0, "2026-12-19")}},
				TokscaleVersion: "4.27.0",
				Source:          "managed",
			}, nil
		},
		UploadEvents: func(ctx context.Context, cfg *config.Config, events []collector.Event, opts uploader.EventsUploadOptions, meta uploader.AgentMeta, poster uploader.Poster) (*uploader.EventsUploadResult, error) {
			return nil, &uploader.UploaderError{
				Message:    "insight events endpoint not found (HTTP 404)",
				ExitCode:   7,
				StatusCode: http.StatusNotFound,
				Cause:      uploader.ErrEventsEndpointNotFound,
			}
		},
		Collect: func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.CollectResult, error) {
			return &collector.CollectResult{
				Document: &mapper.TokscaleDocument{Contributions: []mapper.TokscaleContribution{{
					Date:    "2026-12-19",
					Clients: []mapper.TokscaleClient{{ModelID: "glm-5.2", Tokens: &mapper.TokscaleTokens{Input: 7, Output: 3}}},
				}}},
				TokscaleVersion: "4.27.0",
				Source:          "managed",
			}, nil
		},
		Upload: func(ctx context.Context, cfg *config.Config, points []mapper.Point, reportedAt, stateDir string, meta uploader.AgentMeta, poster uploader.Poster) (*uploader.UploadResult, error) {
			legacyUploadCalled = true
			return &uploader.UploadResult{PointsSent: len(points)}, nil
		},
	}

	if code := app.Run(context.Background(), []string{"run", "--config", cfgPath}); code != 0 {
		t.Fatalf("exit %d (stderr=%s)", code, errBuf.String())
	}
	if !legacyUploadCalled {
		t.Fatalf("expected legacy Upload fallback on events 404")
	}
	if !strings.Contains(errBuf.String(), "WARN reporter: events endpoint unavailable") {
		t.Errorf("expected fallback WARN, got %q", errBuf.String())
	}
	st := state.Read(filepath.Join(dir, "state", "ai-usage-reporter"))
	if st.LastResult == nil || *st.LastResult != "ok" || st.PointsSentLast != 1 || st.EventsSentLast != 0 {
		t.Fatalf("unexpected state: %+v", st)
	}
}

func TestRunEventsUploadFailureNon404ReturnsExitCode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfgPath := writeTestCfg(t, dir, "")

	var out, errBuf bytes.Buffer
	app := &App{
		Stdout: &out,
		Stderr: &errBuf,
		Now:    func() time.Time { return time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC) },
		CollectEvents: func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.EventsResult, error) {
			return &collector.EventsResult{Document: &collector.EventsDocument{}, Source: "managed"}, nil
		},
		UploadEvents: func(ctx context.Context, cfg *config.Config, events []collector.Event, opts uploader.EventsUploadOptions, meta uploader.AgentMeta, poster uploader.Poster) (*uploader.EventsUploadResult, error) {
			return nil, &uploader.UploaderError{Message: "offline", ExitCode: 6}
		},
		Collect: func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.CollectResult, error) {
			t.Fatalf("legacy Collect must not be called on network errors")
			return nil, nil
		},
	}
	if code := app.Run(context.Background(), []string{"run", "--config", cfgPath}); code != 6 {
		t.Fatalf("expected exit 6, got %d", code)
	}
	st := state.Read(filepath.Join(dir, "state", "ai-usage-reporter"))
	if st.LastResult == nil || *st.LastResult != "error" || st.ConsecutiveFailures != 1 {
		t.Fatalf("unexpected state: %+v", st)
	}
}

func TestBuildBackfillChunks(t *testing.T) {
	now := time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC) // 2026-12-19 09:00 UTC+8
	cases := []struct {
		name      string
		since     string
		until     string
		chunkDays int
		want      []backfillChunk
		wantErr   bool
	}{
		{
			name:  "explicit_range_chunk_7",
			since: "2026-12-01", until: "2026-12-15", chunkDays: 7,
			want: []backfillChunk{
				{"2026-12-01", "2026-12-07"},
				{"2026-12-08", "2026-12-14"},
				{"2026-12-15", "2026-12-15"},
			},
		},
		{
			name:  "default_until_is_today_shanghai",
			since: "2026-12-10", until: "", chunkDays: 5,
			want: []backfillChunk{
				{"2026-12-10", "2026-12-14"},
				{"2026-12-15", "2026-12-19"},
			},
		},
		{
			name:  "single_day",
			since: "2026-12-19", until: "2026-12-19", chunkDays: 7,
			want: []backfillChunk{{"2026-12-19", "2026-12-19"}},
		},
		{
			name:  "until_before_since",
			since: "2026-12-19", until: "2026-12-01", chunkDays: 7,
			wantErr: true,
		},
		{
			name:  "bad_since",
			since: "19-12-2026", until: "", chunkDays: 7,
			wantErr: true,
		},
		{
			name:  "bad_chunk_days",
			since: "2026-12-01", until: "2026-12-02", chunkDays: 0,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := buildBackfillChunks(tc.since, tc.until, tc.chunkDays, now)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildBackfillChunks: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("chunks = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("chunk[%d] = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func backfillApp(t *testing.T, eventsByChunk func(since, until string) []collector.Event, uploadFn func(events []collector.Event, opts uploader.EventsUploadOptions) (*uploader.EventsUploadResult, error)) (*App, *bytes.Buffer, *bytes.Buffer, *[]collector.Options, *[]uploader.EventsUploadOptions) {
	t.Helper()
	var out, errBuf bytes.Buffer
	var collectCalls []collector.Options
	var uploadCalls []uploader.EventsUploadOptions
	app := &App{
		Stdout: &out,
		Stderr: &errBuf,
		Stdin:  strings.NewReader(""),
		Now:    func() time.Time { return time.Date(2026, 12, 19, 10, 0, 0, 0, time.FixedZone("UTC+8", 8*3600)) },
		CollectEvents: func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.EventsResult, error) {
			collectCalls = append(collectCalls, opts)
			evs := eventsByChunk(opts.Since, opts.Until)
			return &collector.EventsResult{
				Document:        &collector.EventsDocument{Events: evs},
				TokscaleVersion: "4.27.0",
				Source:          "managed",
			}, nil
		},
		UploadEvents: func(ctx context.Context, cfg *config.Config, events []collector.Event, opts uploader.EventsUploadOptions, meta uploader.AgentMeta, poster uploader.Poster) (*uploader.EventsUploadResult, error) {
			uploadCalls = append(uploadCalls, opts)
			return uploadFn(events, opts)
		},
	}
	return app, &out, &errBuf, &collectCalls, &uploadCalls
}

func TestBackfillDryRunPostsDryRunAndPrintsSummaryWithoutCommit(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfgPath := writeTestCfg(t, dir, `,"event_lookback_days":2`)

	app, out, errBuf, collectCalls, uploadCalls := backfillApp(t,
		func(since, until string) []collector.Event {
			// One event per chunk date range; first chunk has 2 events, second has 1.
			if since == "2026-12-01" {
				return []collector.Event{sampleEvent(0, "2026-12-02"), sampleEvent(1, "2026-12-03")}
			}
			return []collector.Event{sampleEvent(2, "2026-12-09")}
		},
		func(events []collector.Event, opts uploader.EventsUploadOptions) (*uploader.EventsUploadResult, error) {
			if !opts.DryRun {
				t.Errorf("expected DryRun=true")
			}
			switch {
			case opts.BatchID == "backfill-2026-12-01-2026-12-07":
				return &uploader.EventsUploadResult{
					DryRun: true,
					DryRunDates: []uploader.DryRunDateDiff{
						{Date: "2026-12-02", OldTotal: 1, NewTotal: 2, DeltaTotal: 1, Models: []uploader.DryRunModelDiff{{ModelID: "claude-opus-5-5", OldTotal: 1, NewTotal: 2, DeltaTotal: 1, Status: "changed"}}},
					},
				}, nil
			default:
				return &uploader.EventsUploadResult{
					DryRun: true,
					DryRunDates: []uploader.DryRunDateDiff{
						{Date: "2026-12-09", OldTotal: 0, NewTotal: 5, DeltaTotal: 5, Models: []uploader.DryRunModelDiff{{ModelID: "glm-5.2", OldTotal: 0, NewTotal: 5, DeltaTotal: 5, Status: "new"}}},
					},
				}, nil
			}
		})

	// --yes together with --dry-run: dry-run wins and ignores --yes.
	code := app.Run(context.Background(), []string{"backfill", "--config", cfgPath, "--since", "2026-12-01", "--until", "2026-12-14", "--chunk-days", "7", "--dry-run", "--yes"})
	if code != 0 {
		t.Fatalf("exit %d (stderr=%s)", code, errBuf.String())
	}
	if len(*uploadCalls) != 2 || !(*uploadCalls)[0].DryRun || !(*uploadCalls)[1].DryRun {
		t.Fatalf("expected 2 dry-run upload calls, got %+v", *uploadCalls)
	}
	if len(*collectCalls) != 2 || (*collectCalls)[0].Since != "2026-12-01" || (*collectCalls)[0].Until != "2026-12-07" ||
		(*collectCalls)[1].Since != "2026-12-08" || (*collectCalls)[1].Until != "2026-12-14" {
		t.Fatalf("unexpected collect windows: %+v", *collectCalls)
	}
	s := out.String()
	for _, want := range []string{
		"backfill range: 2026-12-01 .. 2026-12-14",
		"chunk 2026-12-01..2026-12-07: 2 events",
		"chunk 2026-12-08..2026-12-14: 1 events",
		"dry-run summary: dates=2 dates_changed=2 old_total=1.000000 new_total=7.000000 delta_total=6.000000",
		"2026-12-02",
		"claude-opus-5-5: 1.000000 -> 2.000000 (changed)",
		"glm-5.2: 0.000000 -> 5.000000 (new)",
		"Re-run without --dry-run and add --yes to commit",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("dry-run stdout missing %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "backfill committed") {
		t.Errorf("dry-run must not print commit summary:\n%s", s)
	}
	// One-shot tool: state.json must be untouched.
	statePath := filepath.Join(dir, "state", "ai-usage-reporter", "state.json")
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("backfill must not write state.json, stat err=%v", err)
	}
}

func TestBackfillYesCommitsAcrossMultipleChunks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfgPath := writeTestCfg(t, dir, "")

	app, out, errBuf, _, uploadCalls := backfillApp(t,
		func(since, until string) []collector.Event {
			if since == "2026-12-01" {
				return []collector.Event{sampleEvent(0, "2026-12-02"), sampleEvent(1, "2026-12-03")}
			}
			return []collector.Event{sampleEvent(2, "2026-12-09")}
		},
		func(events []collector.Event, opts uploader.EventsUploadOptions) (*uploader.EventsUploadResult, error) {
			if opts.DryRun {
				t.Errorf("expected DryRun=false")
			}
			if opts.BatchID == "backfill-2026-12-01-2026-12-07" {
				return &uploader.EventsUploadResult{EventsSent: 2, Received: 2, Inserted: 1, Updated: 1, Unchanged: 0, Dates: []string{"2026-12-02", "2026-12-03"}}, nil
			}
			return &uploader.EventsUploadResult{EventsSent: 1, Received: 1, Inserted: 0, Updated: 0, Unchanged: 1, Dates: []string{"2026-12-03", "2026-12-09"}}, nil
		})

	code := app.Run(context.Background(), []string{"backfill", "--config", cfgPath, "--since", "2026-12-01", "--until", "2026-12-14", "--yes"})
	if code != 0 {
		t.Fatalf("exit %d (stderr=%s)", code, errBuf.String())
	}
	if len(*uploadCalls) != 2 {
		t.Fatalf("expected 2 chunks uploaded, got %d", len(*uploadCalls))
	}
	s := out.String()
	for _, want := range []string{
		"backfill committed: events=3 received=3 inserted=1 updated=1 unchanged=1 dates=3",
		"dates: 2026-12-02,2026-12-03,2026-12-09",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("commit stdout missing %q:\n%s", want, s)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "state", "ai-usage-reporter", "state.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("backfill must not write state.json")
	}
	// No update hint / updater calls; verify updater state untouched too.
	if _, err := os.Stat(filepath.Join(dir, "state", "ai-usage-reporter", "update_state.json")); err == nil {
		t.Errorf("backfill must not touch updater state")
	}
}

func TestBackfillWithoutYesRefusesToWrite(t *testing.T) {
	cases := []struct {
		name    string
		tty     bool
		stdin   string
		wantErr bool
	}{
		{"non_tty_refuses", false, "", true},
		{"tty_answer_no", true, "n\n", true},
		{"tty_answer_empty", true, "\n", true},
		{"tty_answer_yes", true, "yes\n", false},
		{"tty_answer_y", true, "y\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
			t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
			cfgPath := writeTestCfg(t, dir, "")

			app, _, errBuf, collectCalls, uploadCalls := backfillApp(t,
				func(since, until string) []collector.Event { return nil },
				func(events []collector.Event, opts uploader.EventsUploadOptions) (*uploader.EventsUploadResult, error) {
					return &uploader.EventsUploadResult{}, nil
				})
			app.IsTTY = func() bool { return tc.tty }
			app.Stdin = strings.NewReader(tc.stdin)

			code := app.Run(context.Background(), []string{"backfill", "--config", cfgPath, "--since", "2026-12-01", "--until", "2026-12-07"})
			if tc.wantErr {
				if code != 1 {
					t.Fatalf("expected exit 1, got %d (stderr=%s)", code, errBuf.String())
				}
				if len(*collectCalls) != 0 || len(*uploadCalls) != 0 {
					t.Errorf("refused backfill must not collect or upload")
				}
				if !strings.Contains(errBuf.String(), "refusing to write without --yes") && !strings.Contains(errBuf.String(), "aborted") {
					t.Errorf("expected refusal message, got %q", errBuf.String())
				}
				return
			}
			if code != 0 {
				t.Fatalf("expected exit 0, got %d (stderr=%s)", code, errBuf.String())
			}
			if len(*uploadCalls) != 1 {
				t.Fatalf("expected 1 upload call, got %d", len(*uploadCalls))
			}
		})
	}
}

func TestRunEventsEndToEndViaHTTPFallsBackOn404(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake tokscale is unix-only")
	}
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	t.Setenv("TOKSCALE_CONFIG_DIR", filepath.Join(dir, "tokscale-cfg"))

	// Fake tokscale: `events` prints an event, `graph` prints a contribution.
	fakeBin := filepath.Join(dir, "tokscale")
	script := `#!/bin/sh
case "$1" in
  events)
    printf '%s\n' '{"events":[{"eventKey":"claude:sess:msg_1:req_1","timestamp":1797672797973,"date":"2026-12-19","client":"claude","model":"claude-opus-5-5","provider":"anthropic","sessionId":"sess","input":1004,"output":1204775,"cacheRead":96079021,"cacheWrite":2667838,"reasoning":0,"messageCount":1,"cost":57.91}],"processingTimeMs":1,"warnings":[]}'
    ;;
  graph)
    printf '%s\n' '{"contributions":[{"date":"2026-12-19","clients":[{"client":"claude","modelId":"glm-5.2","tokens":{"input":10,"output":5}}]}]}'
    ;;
  *)
    echo "unexpected" >&2; exit 2
    ;;
esac
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	var eventsHit, reportHit bool
	var lastEventsBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/usage/events":
			eventsHit = true
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			lastEventsBody = body
			http.NotFound(w, r)
		case "/api/usage/report":
			reportHit = true
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgPath := filepath.Join(dir, "config.json")
	body := `{"source_id":"mac","insight_url":"` + srv.URL + `","tokscale_bin":` + quoteJSON(fakeBin) + `,"lookback_days":90}`
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	app := &App{
		Stdout: &out,
		Stderr: &errBuf,
		Now:    func() time.Time { return time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC) },
	}
	code := app.Run(context.Background(), []string{"run", "--config", cfgPath})
	if code != 0 {
		t.Fatalf("exit %d (stderr=%s)", code, errBuf.String())
	}
	if !eventsHit || !reportHit {
		t.Fatalf("expected events then legacy report; eventsHit=%v reportHit=%v", eventsHit, reportHit)
	}
	if lastEventsBody["dry_run"] != false {
		t.Errorf("run events payload dry_run = %v", lastEventsBody["dry_run"])
	}
	rawEvents, _ := lastEventsBody["events"].([]any)
	if len(rawEvents) != 1 {
		t.Errorf("expected 1 event posted, got %v", lastEventsBody["events"])
	}
	if !strings.Contains(errBuf.String(), "WARN reporter: events endpoint unavailable") {
		t.Errorf("expected fallback WARN, got %q", errBuf.String())
	}
}

func TestRunEventsEndToEndViaHTTPSucceeds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake tokscale is unix-only")
	}
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	t.Setenv("TOKSCALE_CONFIG_DIR", filepath.Join(dir, "tokscale-cfg"))

	fakeBin := filepath.Join(dir, "tokscale")
	script := `#!/bin/sh
printf '%s\n' '{"events":[{"eventKey":"claude:sess:msg_1:req_1","timestamp":1797672797973,"date":"2026-12-19","client":"claude","model":"claude-opus-5-5","provider":"anthropic","sessionId":"sess","input":1004,"output":1204775,"cacheRead":96079021,"cacheWrite":2667838,"reasoning":0,"messageCount":1,"cost":57.91}],"processingTimeMs":1,"warnings":[]}'
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var reportHit bool
	var gotAuth, gotArgvPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/usage/events":
			gotAuth = r.Header.Get("Authorization")
			gotArgvPath = r.URL.Path
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"ok":true,"dry_run":false,"batch_id":"x","received":1,"inserted":1,"updated":0,"unchanged":0,"dates":["2026-12-19"]}`))
		default:
			reportHit = true
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgPath := filepath.Join(dir, "config.json")
	body := `{"source_id":"mac","insight_url":"` + srv.URL + `","auth_token":"tok","tokscale_bin":` + quoteJSON(fakeBin) + `}`
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	app := &App{
		Stdout: &out,
		Stderr: &errBuf,
		Now:    func() time.Time { return time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC) },
	}
	if code := app.Run(context.Background(), []string{"run", "--config", cfgPath}); code != 0 {
		t.Fatalf("exit %d (stderr=%s)", code, errBuf.String())
	}
	if reportHit {
		t.Errorf("legacy report must not be called when events upload succeeds")
	}
	if gotArgvPath != "/api/usage/events" || gotAuth != "Bearer tok" {
		t.Errorf("path=%q auth=%q", gotArgvPath, gotAuth)
	}
	if !strings.Contains(errBuf.String(), "INFO reporter: sent 1 events (inserted 1, updated 0, unchanged 0)") {
		t.Errorf("unexpected stderr: %q", errBuf.String())
	}
	st := state.Read(filepath.Join(dir, "state", "ai-usage-reporter"))
	if st.EventsSentLast != 1 || st.LastResult == nil || *st.LastResult != "ok" {
		t.Fatalf("unexpected state: %+v", st)
	}
}

func TestBackfillDryRunRealUploaderDoesNotDoubleCountSplitDate(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfgPath := writeTestCfg(t, dir, `,"event_lookback_days":2`)

	// 2026-12-19 carries 4500 events, which the legacy 2000-event chunker would split across
	// 3 requests. The fake server mirrors ai-plan-insight's stateless dry-run preview: each
	// request returns the whole-day diff for every date it touches.
	events := make([]collector.Event, 0, 4500)
	for i := 0; i < 4500; i++ {
		ev := sampleEvent(i, "2026-12-19")
		ev.EventKey = fmt.Sprintf("d19:%d", i)
		ev.Input = 1000
		events = append(events, ev)
	}
	legacy := map[string]float64{"2026-12-19": 1000000}
	postCalls := 0
	fakePoster := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		postCalls++
		var payload uploader.EventsPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		if !payload.DryRun {
			t.Errorf("expected dry_run=true")
		}
		type modelDiff struct {
			ModelID    string  `json:"model_id"`
			OldTotal   float64 `json:"old_total"`
			NewTotal   float64 `json:"new_total"`
			DeltaTotal float64 `json:"delta_total"`
			Status     string  `json:"status"`
		}
		type dateDiff struct {
			Date       string      `json:"date"`
			OldTotal   float64     `json:"old_total"`
			NewTotal   float64     `json:"new_total"`
			DeltaTotal float64     `json:"delta_total"`
			Models     []modelDiff `json:"models"`
		}
		byDate := map[string]float64{}
		for _, ev := range payload.Events {
			byDate[ev.Date] += float64(ev.Input + ev.Output + ev.CacheRead + ev.CacheWrite + ev.Reasoning)
		}
		var dates []string
		for d := range byDate {
			dates = append(dates, d)
		}
		sort.Strings(dates)
		var diffs []dateDiff
		for _, d := range dates {
			old, nw := legacy[d], byDate[d]
			status := "changed"
			if old == 0 {
				status = "new"
			}
			diffs = append(diffs, dateDiff{
				Date: d, OldTotal: old, NewTotal: nw, DeltaTotal: nw - old,
				Models: []modelDiff{{ModelID: "claude-opus-5-5", OldTotal: old, NewTotal: nw, DeltaTotal: nw - old, Status: status}},
			})
		}
		resp, _ := json.Marshal(map[string]any{"ok": true, "dry_run": true, "received": len(payload.Events), "dates": diffs})
		return 200, resp, nil
	}

	app, out, errBuf, _, _ := backfillApp(t,
		func(since, until string) []collector.Event { return events },
		func(evs []collector.Event, opts uploader.EventsUploadOptions) (*uploader.EventsUploadResult, error) {
			return uploader.UploadEvents(context.Background(), &config.Config{SourceID: "mac", InsightURL: "http://127.0.0.1:8765", RequestTimeoutSeconds: 30}, evs, opts, uploader.AgentMeta{}, fakePoster)
		})

	code := app.Run(context.Background(), []string{"backfill", "--config", cfgPath, "--since", "2026-12-19", "--until", "2026-12-19", "--dry-run"})
	if code != 0 {
		t.Fatalf("exit %d (stderr=%s)", code, errBuf.String())
	}
	// One date -> one whole-day request, even with 4500 events.
	if postCalls != 1 {
		t.Fatalf("expected 1 whole-day dry-run POST, got %d", postCalls)
	}
	// old_total is the legacy day total exactly once (not 2x or 3x from chunking), and
	// new_total is the sum of all 4500 events' tokens for the day.
	perEvent := 1000.0 + 200 + 300 + 400
	newTotal := 4500 * perEvent
	wantSummary := fmt.Sprintf("dry-run summary: dates=1 dates_changed=1 old_total=1000000.000000 new_total=%.6f delta_total=%.6f", newTotal, newTotal-1000000)
	if !strings.Contains(out.String(), wantSummary) {
		t.Errorf("dry-run stdout missing %q:\n%s", wantSummary, out.String())
	}
}

func TestBackfillDryRunRejectsDuplicateDatesAcrossChunks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfgPath := writeTestCfg(t, dir, `,"event_lookback_days":2`)

	app, _, errBuf, _, _ := backfillApp(t,
		func(since, until string) []collector.Event { return []collector.Event{sampleEvent(0, "2026-12-02")} },
		func(events []collector.Event, opts uploader.EventsUploadOptions) (*uploader.EventsUploadResult, error) {
			// Both backfill sub-ranges report the same date: summing whole-day previews would
			// double count, so cmdBackfill must fail loudly.
			return &uploader.EventsUploadResult{
				DryRun:      true,
				DryRunDates: []uploader.DryRunDateDiff{{Date: "2026-12-02", OldTotal: 10, NewTotal: 12, DeltaTotal: 2}},
			}, nil
		})
	code := app.Run(context.Background(), []string{"backfill", "--config", cfgPath, "--since", "2026-11-20", "--until", "2026-12-03", "--chunk-days", "7", "--dry-run"})
	if code != 7 {
		t.Fatalf("exit %d, want 7 (stderr=%s)", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "duplicate dry-run date") {
		t.Errorf("stderr missing duplicate-date message: %q", errBuf.String())
	}
}
