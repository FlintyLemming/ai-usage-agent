package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/FlintyLemming/ai-usage-agent/internal/collector"
	"github.com/FlintyLemming/ai-usage-agent/internal/config"
	"github.com/FlintyLemming/ai-usage-agent/internal/installer"
	"github.com/FlintyLemming/ai-usage-agent/internal/mapper"
	"github.com/FlintyLemming/ai-usage-agent/internal/paths"
	"github.com/FlintyLemming/ai-usage-agent/internal/state"
	"github.com/FlintyLemming/ai-usage-agent/internal/updater"
	"github.com/FlintyLemming/ai-usage-agent/internal/uploader"
	"github.com/FlintyLemming/ai-usage-agent/internal/version"
)

// App bundles injectable dependencies for testability.
type App struct {
	Stdout    io.Writer
	Stderr    io.Writer
	Now       func() time.Time
	Collect   func(ctx context.Context, cfg *config.Config, opts collector.Options) (*collector.CollectResult, error)
	Upload    func(ctx context.Context, cfg *config.Config, points []mapper.Point, reportedAt, stateDir string, meta uploader.AgentMeta, poster uploader.Poster) (*uploader.UploadResult, error)
	Update    func(ctx context.Context, opts updater.Options) (*updater.Result, error)
	Install   func(ctx context.Context, opts installer.InstallOptions) (*installer.InstallResult, error)
	Uninstall func(ctx context.Context, opts installer.UninstallOptions) error
}

// DefaultApp constructs a production App instance.
func DefaultApp() *App {
	return &App{
		Stdout:    os.Stdout,
		Stderr:    os.Stderr,
		Now:       time.Now,
		Collect:   collector.Collect,
		Upload:    uploader.Upload,
		Update:    updater.Run,
		Install:   installer.Install,
		Uninstall: installer.Uninstall,
	}
}

// Main runs the CLI with default OS streams and returns the process exit code.
func Main(args []string) int {
	return DefaultApp().Run(context.Background(), args)
}

// Run parses arguments (supporting --config both before and after subcommand) and dispatches.
func (a *App) Run(ctx context.Context, args []string) int {
	if a.Stdout == nil {
		a.Stdout = os.Stdout
	}
	if a.Stderr == nil {
		a.Stderr = os.Stderr
	}
	if a.Now == nil {
		a.Now = time.Now
	}
	if a.Collect == nil {
		a.Collect = collector.Collect
	}
	if a.Upload == nil {
		a.Upload = uploader.Upload
	}
	if a.Update == nil {
		a.Update = updater.Run
	}
	if a.Install == nil {
		a.Install = installer.Install
	}
	if a.Uninstall == nil {
		a.Uninstall = installer.Uninstall
	}

	globalFS := flag.NewFlagSet("ai-usage-reporter", flag.ContinueOnError)
	globalFS.SetOutput(a.Stderr)
	var globalConfig string
	var showVersion bool
	globalFS.StringVar(&globalConfig, "config", "", "config path (default: XDG config path)")
	globalFS.BoolVar(&showVersion, "version", false, "print version and exit")
	globalFS.Usage = func() { a.printUsage() }

	if err := globalFS.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if showVersion {
		fmt.Fprintln(a.Stdout, version.String())
		return 0
	}

	rest := globalFS.Args()
	if len(rest) == 0 {
		a.printUsage()
		return 2
	}

	subcmd := rest[0]
	subArgs := rest[1:]

	switch subcmd {
	case "run":
		return a.cmdRun(ctx, globalConfig, subArgs)
	case "install":
		return a.cmdInstall(ctx, globalConfig, subArgs)
	case "uninstall":
		return a.cmdUninstall(ctx, globalConfig, subArgs)
	case "status":
		return a.cmdStatus(ctx, globalConfig, subArgs)
	case "update":
		return a.cmdUpdate(ctx, globalConfig, subArgs)
	case "version":
		fmt.Fprintln(a.Stdout, version.String())
		return 0
	case "help", "-h", "--help":
		a.printUsage()
		return 0
	default:
		fmt.Fprintf(a.Stderr, "unknown command: %s\n", subcmd)
		a.printUsage()
		return 2
	}
}

func (a *App) printUsage() {
	fmt.Fprintln(a.Stderr, "Usage: ai-usage-reporter [--config PATH] <command> [flags]")
	fmt.Fprintln(a.Stderr, "")
	fmt.Fprintln(a.Stderr, "Commands:")
	fmt.Fprintln(a.Stderr, "  run        Collect usage from tokscale and upload to ai-plan-insight")
	fmt.Fprintln(a.Stderr, "  install    Configure agent (enroll or flags) and install OS scheduler")
	fmt.Fprintln(a.Stderr, "  uninstall  Disable/remove OS scheduler (add --purge to remove data/config)")
	fmt.Fprintln(a.Stderr, "  status     Show agent version, tokscale info, paths, and last run status")
	fmt.Fprintln(a.Stderr, "  update     Check or apply agent & managed tokscale updates")
	fmt.Fprintln(a.Stderr, "  version    Print version and platform")
}

func resolveConfigPath(globalCfg, subCfg string) string {
	if subCfg != "" {
		return subCfg
	}
	if globalCfg != "" {
		return globalCfg
	}
	return paths.ConfigPath()
}

func (a *App) cmdRun(ctx context.Context, globalCfg string, args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	var subCfg string
	fs.StringVar(&subCfg, "config", "", "config path")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	cfgPath := resolveConfigPath(globalCfg, subCfg)
	return a.executeRun(ctx, cfgPath)
}

func (a *App) executeRun(ctx context.Context, cfgPath string) int {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(a.Stderr, "config error: %v\n", err)
		var ce *config.ConfigError
		if errors.As(err, &ce) {
			return ce.ExitCode
		}
		return 2
	}

	stateDir := paths.StateDir()
	_ = os.MkdirAll(stateDir, 0o700)
	dataDir := cfg.ResolvedDataDir()
	now := a.Now()
	nowISO := now.Format(time.RFC3339)

	prior := state.Read(stateDir)
	consecutive := prior.ConsecutiveFailures

	collectRes, err := a.Collect(ctx, cfg, collector.Options{
		DataDir: dataDir,
		Now:     now,
	})
	if err != nil {
		errMsg := err.Error()
		resStr := "error"
		_, _ = state.Update(stateDir, func(s *state.State) {
			s.LastRunAt = &nowISO
			s.LastResult = &resStr
			s.LastError = &errMsg
			s.ConsecutiveFailures = consecutive + 1
			s.PointsSentLast = 0
		})
		a.handleRunFailureRollback(stateDir, dataDir, now)
		fmt.Fprintf(a.Stderr, "collector error: %v\n", err)
		var colErr *collector.CollectorError
		if errors.As(err, &colErr) {
			return colErr.ExitCode
		}
		return 4
	}

	points := mapper.MapPoints(collectRes.Document)
	reportedAt := collector.LocalToday(now)
	meta := uploader.AgentMeta{
		AgentVersion:    version.Version,
		TokscaleVersion: collectRes.TokscaleVersion,
		AgentPlatform:   version.Platform(),
	}

	uploadRes, err := a.Upload(ctx, cfg, points, reportedAt, stateDir, meta, nil)
	if err != nil {
		errMsg := err.Error()
		resStr := "error"
		_, _ = state.Update(stateDir, func(s *state.State) {
			s.LastRunAt = &nowISO
			s.LastResult = &resStr
			s.LastError = &errMsg
			s.ConsecutiveFailures = consecutive + 1
			s.PointsSentLast = 0
		})
		a.handleRunFailureRollback(stateDir, dataDir, now)
		fmt.Fprintf(a.Stderr, "uploader error: %v\n", err)
		var upErr *uploader.UploaderError
		if errors.As(err, &upErr) {
			return upErr.ExitCode
		}
		return 7
	}

	okStr := "ok"
	_, _ = state.Update(stateDir, func(s *state.State) {
		s.LastRunAt = &nowISO
		s.LastResult = &okStr
		s.LastError = nil
		s.ConsecutiveFailures = 0
		s.PointsSentLast = uploadRes.PointsSent
	})
	updater.RecordRunSuccess(stateDir, version.Version)

	fmt.Fprintf(a.Stderr, "INFO reporter: sent %d points\n", uploadRes.PointsSent)

	// Refresh scheduler units if unit schema version was bumped.
	if err := installer.RefreshUnitsIfNeeded(cfgPath, stateDir, dataDir); err != nil {
		fmt.Fprintf(a.Stderr, "WARN reporter: unit refresh failed: %v\n", err)
	}

	// Server-driven auto-update ONLY runs after upload succeeds, and never fails exit code 0.
	if cfg.AutoUpdateEnabled() && uploadRes.Update != nil {
		a.maybeAutoUpdate(ctx, cfg, stateDir, dataDir, collectRes.Source, collectRes.TokscaleVersion, uploadRes.Update, now)
	}

	return 0
}

func (a *App) handleRunFailureRollback(stateDir, dataDir string, now time.Time) {
	rolledBackTo, rbErr := updater.RecordRunFailureAndMaybeRollback(stateDir, dataDir, runtime.GOOS, version.Version, now)
	if rbErr != nil {
		fmt.Fprintf(a.Stderr, "WARN reporter: rollback check error: %v\n", rbErr)
	} else if rolledBackTo != "" {
		fmt.Fprintf(a.Stderr, "WARN reporter: rolled back agent pointer to %s after consecutive run failures\n", rolledBackTo)
	}
}

func (a *App) maybeAutoUpdate(ctx context.Context, cfg *config.Config, stateDir, dataDir, tokscaleSource, currentTokscaleVer string, hint *uploader.UpdateHint, now time.Time) {
	wantAgent := version.Normalize(hint.AgentVersion)
	wantTokscale := version.Normalize(hint.TokscaleVersion)
	curAgent := version.Normalize(version.Version)

	// When a custom tokscale_bin override is configured, skip managed tokscale
	// auto-updates so we never loop re-downloading managed tokscale when the
	// custom binary's version differs from the server's desired version.
	customTokscale := cfg.TokscaleBin != "" && cfg.TokscaleBin != "npx"
	curTokscale := ""
	if !customTokscale {
		if _, managedVer, ok := paths.ResolveCurrentTokscale(dataDir, runtime.GOOS); ok && managedVer != "" {
			curTokscale = version.Normalize(managedVer)
		} else if tokscaleSource == "managed" {
			curTokscale = version.Normalize(currentTokscaleVer)
		}
	}

	agentDiffers := wantAgent != "" && wantAgent != curAgent
	tokscaleDiffers := !customTokscale && wantTokscale != "" && wantTokscale != curTokscale
	if !agentDiffers && !tokscaleDiffers {
		return
	}

	st := state.Read(stateDir)
	if !updater.ShouldAttemptAutoUpdate(st, now) {
		fmt.Fprintf(a.Stderr, "INFO reporter: auto-update deferred by backoff until %s\n", st.NextUpdateAllowedAt)
		return
	}

	manifestURL := strings.TrimSpace(hint.ManifestURL)
	if manifestURL == "" {
		manifestURL = cfg.ResolvedManifestURL()
	}

	updRes, err := a.Update(ctx, updater.Options{
		Config:                 cfg,
		StateDir:               stateDir,
		DataDir:                dataDir,
		ManifestURL:            manifestURL,
		AgentOnly:              customTokscale,
		CurrentAgentVersion:    version.Version,
		CurrentTokscaleVersion: curTokscale,
		Now:                    a.Now,
	})
	if err != nil {
		if errors.Is(err, state.ErrUpdateLocked) {
			fmt.Fprintf(a.Stderr, "INFO reporter: auto-update skipped (lock held)\n")
			return
		}
		updater.RecordUpdateFailure(stateDir, err, now)
		fmt.Fprintf(a.Stderr, "WARN reporter: auto-update failed: %v\n", err)
		return
	}

	updater.RecordUpdateSuccess(stateDir, now)
	if updRes.Agent.Updated {
		fmt.Fprintf(a.Stderr, "INFO reporter: updated agent %s -> %s\n", updRes.Agent.CurrentVersion, updRes.Agent.TargetVersion)
	}
	if updRes.Tokscale.Updated {
		fmt.Fprintf(a.Stderr, "INFO reporter: updated tokscale %s -> %s\n", updRes.Tokscale.CurrentVersion, updRes.Tokscale.TargetVersion)
	}
}

func (a *App) cmdInstall(ctx context.Context, globalCfg string, args []string) int {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var (
		subCfg         string
		enrollToken    string
		reEnroll       bool
		serverURL      string
		insightURL     string
		sourceID       string
		authToken      string
		manifestURL    string
		noAutoUpdate   bool
		activate       bool
		noActivate     bool
		skipInitialRun bool
	)

	fs.StringVar(&subCfg, "config", "", "config path")
	fs.StringVar(&enrollToken, "enroll", "", "enrollment token from ai-plan-insight")
	fs.BoolVar(&reEnroll, "re-enroll", false, "replace an existing enrollment while keeping its source ID unless --source-id is given")
	fs.StringVar(&serverURL, "server-url", "", "ai-plan-insight base URL for enrollment")
	fs.StringVar(&insightURL, "insight-url", "", "ai-plan-insight base URL")
	fs.StringVar(&sourceID, "source-id", "", "unique source identifier for this device")
	fs.String("source-label", "", "deprecated and ignored (set display names in the admin page)")
	fs.StringVar(&authToken, "auth-token", "", "bearer token for usage push API")
	fs.StringVar(&manifestURL, "manifest-url", "", "custom update manifest URL")
	fs.BoolVar(&noAutoUpdate, "no-auto-update", false, "disable automatic updates")
	fs.BoolVar(&activate, "activate", false, "activate the OS scheduler after writing units")
	fs.BoolVar(&noActivate, "no-activate", false, "do not activate the OS scheduler")
	fs.BoolVar(&skipInitialRun, "skip-initial-run", false, "skip initial collection check when --activate is used")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	hasAuthToken := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "source-label":
			fmt.Fprintln(a.Stderr, "Ignoring --source-label. Set the device display name in the admin page.")
		case "auth-token":
			hasAuthToken = true
		}
	})

	if noActivate {
		activate = false
	}

	cfgPath := resolveConfigPath(globalCfg, subCfg)
	res, err := a.Install(ctx, installer.InstallOptions{
		ConfigPath:   cfgPath,
		EnrollToken:  enrollToken,
		ReEnroll:     reEnroll,
		ServerURL:    serverURL,
		InsightURL:   insightURL,
		SourceID:     sourceID,
		AuthToken:    authToken,
		HasAuthToken: hasAuthToken,
		ManifestURL:  manifestURL,
		NoAutoUpdate: noAutoUpdate,
		Activate:     activate,
	})
	if err != nil {
		fmt.Fprintf(a.Stderr, "install error: %v\n", err)
		return 2
	}

	fmt.Fprintf(a.Stdout, "config: %s\n", res.ConfigPath)
	if res.PlistPath != "" {
		fmt.Fprintf(a.Stdout, "launchd plist: %s\n", res.PlistPath)
	}
	if res.ServicePath != "" {
		fmt.Fprintf(a.Stdout, "systemd service: %s\n", res.ServicePath)
		fmt.Fprintf(a.Stdout, "systemd timer: %s\n", res.TimerPath)
	}
	if res.TaskXMLPath != "" {
		fmt.Fprintf(a.Stdout, "task scheduler XML: %s\n", res.TaskXMLPath)
		fmt.Fprintf(a.Stdout, "wrapper bat: %s\n", res.TaskBatPath)
		fmt.Fprintf(a.Stdout, "wrapper vbs: %s\n", res.TaskVBSPath)
	}

	if res.Activated {
		fmt.Fprintln(a.Stdout, "scheduler: activated")
		if !skipInitialRun {
			code := a.executeRun(ctx, cfgPath)
			if code != 0 {
				fmt.Fprintf(a.Stderr, "WARN install: initial run exited with code %d (non-fatal; scheduler is active and will retry)\n", code)
			} else {
				fmt.Fprintln(a.Stdout, "initial run: ok")
			}
		}
	} else {
		for _, hint := range res.Hints {
			fmt.Fprintf(a.Stdout, "hint: %s\n", hint)
		}
		if !res.Enrolled && insightURL == "" {
			fmt.Fprintln(a.Stdout, "Edit the config to confirm source_id, then activate.")
		}
	}

	return 0
}

func (a *App) cmdUninstall(ctx context.Context, globalCfg string, args []string) int {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	var subCfg string
	var purge bool
	fs.StringVar(&subCfg, "config", "", "config path")
	fs.BoolVar(&purge, "purge", false, "also remove config, state, and managed binary data directories")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	cfgPath := resolveConfigPath(globalCfg, subCfg)
	if err := a.Uninstall(ctx, installer.UninstallOptions{
		ConfigPath: cfgPath,
		Purge:      purge,
	}); err != nil {
		fmt.Fprintf(a.Stderr, "uninstall error: %v\n", err)
		return 2
	}
	if purge {
		fmt.Fprintln(a.Stdout, "uninstalled scheduler units and purged config/state/data directories")
	} else {
		fmt.Fprintln(a.Stdout, "uninstalled scheduler units (config and state left intact)")
	}
	return 0
}

func (a *App) cmdStatus(ctx context.Context, globalCfg string, args []string) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	var subCfg string
	fs.StringVar(&subCfg, "config", "", "config path")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	cfgPath := resolveConfigPath(globalCfg, subCfg)
	stateDir := paths.StateDir()
	cfg, _ := config.Load(cfgPath)
	dataDir := paths.DataDir("")
	if cfg != nil {
		dataDir = cfg.ResolvedDataDir()
	}

	tokInfo := collector.ProbeTokscaleInfo(ctx, cfg, dataDir, runtime.GOOS)
	s := state.Read(stateDir)

	fmt.Fprintf(a.Stdout, "agent_version:        %s\n", version.Version)
	fmt.Fprintf(a.Stdout, "agent_platform:       %s\n", version.Platform())
	fmt.Fprintf(a.Stdout, "tokscale_source:      %s\n", tokInfo.Source)
	fmt.Fprintf(a.Stdout, "tokscale_path:        %s\n", displayOrNone(tokInfo.BinaryPath))
	fmt.Fprintf(a.Stdout, "tokscale_version:     %s\n", displayOrNone(tokInfo.Version))
	fmt.Fprintf(a.Stdout, "config_path:          %s\n", cfgPath)
	fmt.Fprintf(a.Stdout, "state_dir:            %s\n", stateDir)
	fmt.Fprintf(a.Stdout, "data_dir:             %s\n", dataDir)
	fmt.Fprintf(a.Stdout, "last_run_at:          %s\n", ptrOrNone(s.LastRunAt))
	fmt.Fprintf(a.Stdout, "last_result:          %s\n", ptrOrNone(s.LastResult))
	fmt.Fprintf(a.Stdout, "last_error:           %s\n", ptrOrNone(s.LastError))
	fmt.Fprintf(a.Stdout, "consecutive_failures: %d\n", s.ConsecutiveFailures)
	fmt.Fprintf(a.Stdout, "points_sent_last:     %d\n", s.PointsSentLast)
	fmt.Fprintf(a.Stdout, "pending_count:        %d\n", s.PendingCount)
	if s.PendingVerifyVersion != "" {
		fmt.Fprintf(a.Stdout, "pending_verify:       %s (failures: %d)\n", s.PendingVerifyVersion, s.PendingVerifyFailures)
	}
	if s.LastUpdateError != "" {
		fmt.Fprintf(a.Stdout, "last_update_error:    %s\n", s.LastUpdateError)
	}
	return 0
}

func (a *App) cmdUpdate(ctx context.Context, globalCfg string, args []string) int {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	var (
		subCfg       string
		checkOnly    bool
		force        bool
		manifestURL  string
		agentOnly    bool
		tokscaleOnly bool
	)
	fs.StringVar(&subCfg, "config", "", "config path")
	fs.BoolVar(&checkOnly, "check", false, "check for available updates without installing")
	fs.BoolVar(&force, "force", false, "reinstall even if already at target version")
	fs.StringVar(&manifestURL, "manifest-url", "", "override manifest URL")
	fs.BoolVar(&agentOnly, "agent-only", false, "only update ai-usage-reporter")
	fs.BoolVar(&tokscaleOnly, "tokscale-only", false, "only update managed tokscale")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if agentOnly && tokscaleOnly {
		fmt.Fprintln(a.Stderr, "update error: --agent-only and --tokscale-only are mutually exclusive")
		return 2
	}

	cfgPath := resolveConfigPath(globalCfg, subCfg)
	cfg, cfgErr := config.Load(cfgPath)
	if cfgErr != nil && strings.TrimSpace(manifestURL) == "" {
		fmt.Fprintf(a.Stderr, "config error: %v\n", cfgErr)
		return 2
	}

	stateDir := paths.StateDir()
	dataDir := paths.DataDir("")
	if cfg != nil {
		dataDir = cfg.ResolvedDataDir()
	}

	res, err := a.Update(ctx, updater.Options{
		Config:       cfg,
		StateDir:     stateDir,
		DataDir:      dataDir,
		ManifestURL:  manifestURL,
		CheckOnly:    checkOnly,
		Force:        force,
		AgentOnly:    agentOnly,
		TokscaleOnly: tokscaleOnly,
		Now:          a.Now,
	})
	if err != nil {
		fmt.Fprintf(a.Stderr, "update error: %v\n", err)
		return 1
	}

	if checkOnly {
		fmt.Fprintf(a.Stdout, "manifest: %s (%s)\n", res.ManifestURL, res.Platform)
		if !tokscaleOnly {
			fmt.Fprintf(a.Stdout, "agent:    current=%s target=%s update_needed=%v\n",
				displayOrNone(res.Agent.CurrentVersion), displayOrNone(res.Agent.TargetVersion), res.Agent.UpdateNeeded)
		}
		if !agentOnly {
			fmt.Fprintf(a.Stdout, "tokscale: current=%s target=%s update_needed=%v\n",
				displayOrNone(res.Tokscale.CurrentVersion), displayOrNone(res.Tokscale.TargetVersion), res.Tokscale.UpdateNeeded)
		}
		return 0
	}

	updater.RecordUpdateSuccess(stateDir, a.Now())
	if !tokscaleOnly {
		if res.Agent.Updated {
			fmt.Fprintf(a.Stdout, "agent: updated %s -> %s (%s)\n", displayOrNone(res.Agent.CurrentVersion), res.Agent.TargetVersion, res.Agent.BinaryPath)
		} else {
			fmt.Fprintf(a.Stdout, "agent: up to date (%s)\n", displayOrNone(res.Agent.CurrentVersion))
		}
	}
	if !agentOnly {
		if res.Tokscale.Updated {
			fmt.Fprintf(a.Stdout, "tokscale: updated %s -> %s (%s)\n", displayOrNone(res.Tokscale.CurrentVersion), res.Tokscale.TargetVersion, res.Tokscale.BinaryPath)
		} else {
			fmt.Fprintf(a.Stdout, "tokscale: up to date (%s)\n", displayOrNone(res.Tokscale.CurrentVersion))
		}
	}
	return 0
}

func ptrOrNone(s *string) string {
	if s == nil || *s == "" {
		return "None"
	}
	return *s
}

func displayOrNone(s string) string {
	if s == "" {
		return "None"
	}
	return s
}
