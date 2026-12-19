package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/FlintyLemming/ai-usage-agent/internal/config"
	"github.com/FlintyLemming/ai-usage-agent/internal/mapper"
	"github.com/FlintyLemming/ai-usage-agent/internal/paths"
	"github.com/FlintyLemming/ai-usage-agent/internal/tokscalesettings"
	"github.com/FlintyLemming/ai-usage-agent/internal/version"
)

// TokscaleTimeout matches the original Python 240s timeout.
const TokscaleTimeout = 240 * time.Second

// ShanghaiLocation is the fixed UTC+8 zone matching Asia/Shanghai and ai-plan-insight.
// Using FixedZone avoids relying on host zoneinfo files under CGO_ENABLED=0 builds.
var ShanghaiLocation = time.FixedZone(tokscalesettings.LockedTimezone, 8*3600)

// CollectorError maps tokscale invocation failures to exit codes 3, 4, or 5.
type CollectorError struct {
	Message  string
	ExitCode int
}

func (e *CollectorError) Error() string {
	return e.Message
}

// CommandResult captures stdout/stderr/exit code from running a subprocess.
type CommandResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
	TimedOut bool
	Err      error
}

// Runner executes a command with arguments and environment variables.
type Runner func(ctx context.Context, argv []string, env []string) CommandResult

// Options customizes Collect for testing or cross-OS simulation.
type Options struct {
	DataDir           string
	GOOS              string
	TokscaleConfigDir string
	Now               time.Time
	Timeout           time.Duration
	Runner            Runner
	LookPath          func(file string) (string, error)

	// Since and Until are used by CollectEvents to bound the export window.
	// When Since is empty, CollectEvents falls back to SinceDate(cfg.EventLookbackDays, opts.Now).
	// Until is optional; empty means "no upper bound".
	Since string
	Until string
}

// CollectResult holds the parsed tokscale document and metadata about the invoked binary.
type CollectResult struct {
	Document        *mapper.TokscaleDocument
	TokscaleVersion string
	BinaryPath      string
	Source          string // "custom", "managed", or "npx"
}

// Event is one per-message usage record emitted by `tokscale events --json`.
// Field names and JSON tags mirror tokscale's output verbatim; the same object is
// forwarded to ai-plan-insight's POST /api/usage/events.
type Event struct {
	EventKey     string  `json:"eventKey"`
	Timestamp    int64   `json:"timestamp"`
	Date         string  `json:"date"`
	Client       string  `json:"client"`
	Model        string  `json:"model"`
	Provider     string  `json:"provider"`
	SessionID    string  `json:"sessionId"`
	Input        int64   `json:"input"`
	Output       int64   `json:"output"`
	CacheRead    int64   `json:"cacheRead"`
	CacheWrite   int64   `json:"cacheWrite"`
	Reasoning    int64   `json:"reasoning"`
	MessageCount int64   `json:"messageCount"`
	Cost         float64 `json:"cost"`
}

// EventsDocument is the parsed stdout of `tokscale events --json`.
type EventsDocument struct {
	Events           []Event  `json:"events"`
	ProcessingTimeMs int64    `json:"processingTimeMs"`
	Warnings         []string `json:"warnings"`
}

// EventsResult holds the parsed events document and metadata about the invoked binary.
type EventsResult struct {
	Document        *EventsDocument
	TokscaleVersion string
	BinaryPath      string
	Source          string // "custom", "managed", or "npx"
}

// ErrEventsUnsupported is matched (via errors.Is) when the resolved tokscale binary
// does not implement the `events` subcommand (older tokscale builds).
var ErrEventsUnsupported = errors.New("tokscale events subcommand unsupported")

// EventsUnsupportedError wraps ErrEventsUnsupported with the raw stderr for diagnostics.
type EventsUnsupportedError struct {
	Message  string
	ExitCode int
	Stderr   string
}

func (e *EventsUnsupportedError) Error() string { return e.Message }

// Unwrap makes errors.Is(err, ErrEventsUnsupported) report true.
func (e *EventsUnsupportedError) Unwrap() error { return ErrEventsUnsupported }

// TokscaleInfo describes the resolved tokscale binary for status reporting.
type TokscaleInfo struct {
	BinaryPath string
	Version    string
	Source     string // "custom", "managed", "npx", or "none"
}

// SinceDate returns "YYYY-MM-DD" equal to today (Asia/Shanghai, UTC+8) minus lookbackDays.
// tokscale's scanner.bucketTimezone is locked to Asia/Shanghai, so the collection window
// is anchored to the same UTC+8 calendar day.
func SinceDate(lookbackDays int, now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	return now.In(ShanghaiLocation).AddDate(0, 0, -lookbackDays).Format("2006-01-02")
}

// LocalToday returns today's YYYY-MM-DD in Asia/Shanghai (UTC+8), matching the locked
// tokscale bucketing timezone and ai-plan-insight's freeze watermark.
func LocalToday(now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	return now.In(ShanghaiLocation).Format("2006-01-02")
}

// ResolveInvocation decides which tokscale binary and arguments to run following:
//  1. Explicit config.tokscale_bin (non-empty and != "npx")
//  2. Managed tokscale in <data_dir>/tokscale-current/bin/tokscale[.exe]
//  3. Fallback to npx tokscale@latest graph
func ResolveInvocation(cfg *config.Config, since string, opts Options) (argv []string, source string, managedVer string, err error) {
	return resolveInvocation(cfg, []string{"graph"}, []string{"tokscale@latest", "graph"}, since, "", opts)
}

// ResolveEventsInvocation resolves the binary and args for `tokscale events --json`.
// Custom tokscale_args (when present) replace the default `events --json --no-spinner` prefix.
func ResolveEventsInvocation(cfg *config.Config, since, until string, opts Options) (argv []string, source string, managedVer string, err error) {
	defaultArgs := []string{"events", "--json", "--no-spinner"}
	npxDefaultArgs := []string{"tokscale@latest", "events", "--json", "--no-spinner"}
	return resolveInvocation(cfg, defaultArgs, npxDefaultArgs, since, until, opts)
}

func resolveInvocation(cfg *config.Config, defaultArgs, npxDefaultArgs []string, since, until string, opts Options) (argv []string, source string, managedVer string, err error) {
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	dataDir := opts.DataDir
	if dataDir == "" {
		dataDir = cfg.ResolvedDataDir()
	}
	lookPath := opts.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}

	appendBounds := func(args []string) []string {
		args = append(args, "--since", since)
		if until != "" {
			args = append(args, "--until", until)
		}
		return args
	}

	// 1) Explicit custom tokscale_bin override (other than "" or "npx").
	if cfg.TokscaleBin != "" && cfg.TokscaleBin != "npx" {
		binPath, err := resolveBinary(cfg.TokscaleBin, goos, lookPath)
		if err != nil {
			return nil, "", "", err
		}
		var args []string
		if cfg.HasTokscaleArgs {
			args = append([]string{}, cfg.TokscaleArgs...)
		} else {
			args = append([]string{}, defaultArgs...)
		}
		args = appendBounds(args)
		return append([]string{binPath}, args...), "custom", "", nil
	}

	// 2) Managed tokscale binary.
	if managedBin, ver, ok := paths.ResolveCurrentTokscale(dataDir, goos); ok {
		if isExecutableFile(managedBin, goos) {
			args := append([]string{}, defaultArgs...)
			args = appendBounds(args)
			return append([]string{managedBin}, args...), "managed", version.Normalize(ver), nil
		}
	}

	// 3) Fallback to npx.
	binPath, err := resolveBinary("npx", goos, lookPath)
	if err != nil {
		return nil, "", "", err
	}
	var args []string
	if cfg.TokscaleBin == "npx" && cfg.HasTokscaleArgs && len(cfg.TokscaleArgs) > 0 {
		args = append([]string{}, cfg.TokscaleArgs...)
	} else {
		args = append([]string{}, npxDefaultArgs...)
	}
	args = appendBounds(args)
	return append([]string{binPath}, args...), "npx", "", nil
}

// Collect invokes tokscale and parses stdout JSON into a TokscaleDocument.
func Collect(ctx context.Context, cfg *config.Config, opts Options) (*CollectResult, error) {
	since := SinceDate(cfg.LookbackDays, opts.Now)
	argv, source, managedVer, err := ResolveInvocation(cfg, since, opts)
	if err != nil {
		return nil, err
	}

	if _, _, err := tokscalesettings.EnsureShanghaiTimezone(tokscalesettings.Options{
		GOOS:      opts.GOOS,
		ConfigDir: opts.TokscaleConfigDir,
	}); err != nil {
		return nil, &CollectorError{
			Message:  fmt.Sprintf("lock tokscale timezone: %v", err),
			ExitCode: 4,
		}
	}

	env := append([]string{}, os.Environ()...)
	if isNPXBinary(argv[0]) {
		env = setEnv(env, "npm_config_yes", "true")
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = TokscaleTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	runner := opts.Runner
	if runner == nil {
		runner = defaultRunner
	}

	res := runner(runCtx, argv, env)
	if res.TimedOut || errors.Is(res.Err, context.DeadlineExceeded) {
		return nil, &CollectorError{
			Message:  fmt.Sprintf("tokscale timed out after %d seconds", int(timeout.Seconds())),
			ExitCode: 4,
		}
	}
	if res.ExitCode != 0 {
		stderr := strings.TrimSpace(string(res.Stderr))
		return nil, &CollectorError{
			Message:  fmt.Sprintf("tokscale exited %d: %s", res.ExitCode, stderr),
			ExitCode: 4,
		}
	}
	if res.Err != nil {
		return nil, &CollectorError{
			Message:  fmt.Sprintf("tokscale execution error: %v", res.Err),
			ExitCode: 4,
		}
	}

	doc, err := parseTokscaleJSON(res.Stdout)
	if err != nil {
		return nil, err
	}

	tokVer := managedVer
	if tokVer == "" && doc.Meta != nil && strings.TrimSpace(doc.Meta.Version) != "" {
		tokVer = version.Normalize(doc.Meta.Version)
	}
	if tokVer == "" && source != "npx" && opts.Runner == nil {
		tokVer = probeBinaryVersion(ctx, argv[0])
	}

	return &CollectResult{
		Document:        doc,
		TokscaleVersion: tokVer,
		BinaryPath:      argv[0],
		Source:          source,
	}, nil
}

// CollectEvents invokes `tokscale events --json` and parses stdout into an EventsDocument.
// When opts.Since is empty it defaults to SinceDate(cfg.EventLookbackDays, opts.Now).
// If the resolved tokscale predates the `events` subcommand, the returned error matches
// ErrEventsUnsupported so callers can fall back to the legacy graph flow.
func CollectEvents(ctx context.Context, cfg *config.Config, opts Options) (*EventsResult, error) {
	since := opts.Since
	if since == "" {
		lookback := cfg.EventLookbackDays
		if lookback <= 0 {
			lookback = config.DefaultEventLookbackDays
		}
		since = SinceDate(lookback, opts.Now)
	}
	argv, source, managedVer, err := ResolveEventsInvocation(cfg, since, opts.Until, opts)
	if err != nil {
		return nil, err
	}

	if _, _, err := tokscalesettings.EnsureShanghaiTimezone(tokscalesettings.Options{
		GOOS:      opts.GOOS,
		ConfigDir: opts.TokscaleConfigDir,
	}); err != nil {
		return nil, &CollectorError{
			Message:  fmt.Sprintf("lock tokscale timezone: %v", err),
			ExitCode: 4,
		}
	}

	env := append([]string{}, os.Environ()...)
	if isNPXBinary(argv[0]) {
		env = setEnv(env, "npm_config_yes", "true")
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = TokscaleTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	runner := opts.Runner
	if runner == nil {
		runner = defaultRunner
	}

	res := runner(runCtx, argv, env)
	if res.TimedOut || errors.Is(res.Err, context.DeadlineExceeded) {
		return nil, &CollectorError{
			Message:  fmt.Sprintf("tokscale timed out after %d seconds", int(timeout.Seconds())),
			ExitCode: 4,
		}
	}
	if res.ExitCode != 0 {
		stderr := strings.TrimSpace(string(res.Stderr))
		if IsEventsUnsupportedStderr(stderr) {
			return nil, &EventsUnsupportedError{
				Message:  fmt.Sprintf("tokscale does not support the events subcommand: %s", stderr),
				ExitCode: 4,
				Stderr:   stderr,
			}
		}
		return nil, &CollectorError{
			Message:  fmt.Sprintf("tokscale exited %d: %s", res.ExitCode, stderr),
			ExitCode: 4,
		}
	}
	if res.Err != nil {
		return nil, &CollectorError{
			Message:  fmt.Sprintf("tokscale execution error: %v", res.Err),
			ExitCode: 4,
		}
	}

	doc, err := parseEventsJSON(res.Stdout)
	if err != nil {
		return nil, err
	}

	tokVer := managedVer
	if tokVer == "" && source != "npx" && opts.Runner == nil {
		tokVer = probeBinaryVersion(ctx, argv[0])
	}

	return &EventsResult{
		Document:        doc,
		TokscaleVersion: tokVer,
		BinaryPath:      argv[0],
		Source:          source,
	}, nil
}

// IsEventsUnsupportedStderr reports whether a clap-style error message indicates
// that the tokscale binary does not know the `events` subcommand.
func IsEventsUnsupportedStderr(stderr string) bool {
	lower := strings.ToLower(stderr)
	for _, needle := range []string{
		"unrecognized subcommand",
		"invalid subcommand",
		"unknown subcommand",
		"unexpected argument 'events'",
		"unexpected argument \"events\"",
		"found argument 'events'",
		"no such subcommand",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func parseEventsJSON(raw []byte) (*EventsDocument, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, &CollectorError{
			Message:  "tokscale events stdout not valid JSON: expected JSON object",
			ExitCode: 5,
		}
	}
	var doc EventsDocument
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, &CollectorError{
			Message:  fmt.Sprintf("tokscale events stdout not valid JSON: %v", err),
			ExitCode: 5,
		}
	}
	if doc.Events == nil {
		doc.Events = []Event{}
	}
	return &doc, nil
}

// ProbeTokscaleInfo inspects the configured/managed tokscale without running a full graph.
func ProbeTokscaleInfo(ctx context.Context, cfg *config.Config, dataDir, goos string) TokscaleInfo {
	if goos == "" {
		goos = runtime.GOOS
	}
	if dataDir == "" {
		if cfg != nil {
			dataDir = cfg.ResolvedDataDir()
		} else {
			dataDir = paths.DataDir("")
		}
	}
	if cfg != nil && cfg.TokscaleBin != "" && cfg.TokscaleBin != "npx" {
		if binPath, err := resolveBinary(cfg.TokscaleBin, goos, exec.LookPath); err == nil {
			ver := ""
			if !isNPXBinary(binPath) {
				ver = probeBinaryVersion(ctx, binPath)
			}
			return TokscaleInfo{BinaryPath: binPath, Version: ver, Source: "custom"}
		}
	}
	if managedBin, ver, ok := paths.ResolveCurrentTokscale(dataDir, goos); ok && isExecutableFile(managedBin, goos) {
		v := version.Normalize(ver)
		if v == "" {
			v = probeBinaryVersion(ctx, managedBin)
		}
		return TokscaleInfo{BinaryPath: managedBin, Version: v, Source: "managed"}
	}
	if binPath, err := exec.LookPath("npx"); err == nil {
		return TokscaleInfo{BinaryPath: binPath, Version: "", Source: "npx"}
	}
	return TokscaleInfo{Source: "none"}
}

func parseTokscaleJSON(raw []byte) (*mapper.TokscaleDocument, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, &CollectorError{
			Message:  "tokscale stdout not valid JSON: expected JSON object",
			ExitCode: 5,
		}
	}
	var doc mapper.TokscaleDocument
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, &CollectorError{
			Message:  fmt.Sprintf("tokscale stdout not valid JSON: %v", err),
			ExitCode: 5,
		}
	}
	return &doc, nil
}

func defaultRunner(ctx context.Context, argv []string, env []string) CommandResult {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Stdin = nil
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return CommandResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitCode: 0}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return CommandResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), TimedOut: true, Err: context.DeadlineExceeded}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return CommandResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitCode: exitErr.ExitCode(), Err: err}
	}
	return CommandResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitCode: 1, Err: err}
}

func resolveBinary(nameOrPath, goos string, lookPath func(string) (string, error)) (string, error) {
	hasSep := strings.ContainsRune(nameOrPath, '/') || strings.ContainsRune(nameOrPath, '\\')
	if hasSep {
		if isExecutableFile(nameOrPath, goos) {
			return nameOrPath, nil
		}
		return "", &CollectorError{
			Message:  fmt.Sprintf("tokscale launcher not executable: %s (default launcher is managed tokscale or `npx`)", nameOrPath),
			ExitCode: 3,
		}
	}
	resolved, err := lookPath(nameOrPath)
	if err != nil || resolved == "" {
		return "", &CollectorError{
			Message:  fmt.Sprintf("tokscale launcher '%s' not found on PATH (default launcher is managed tokscale or `npx`)", nameOrPath),
			ExitCode: 3,
		}
	}
	if !isExecutableFile(resolved, goos) {
		return "", &CollectorError{
			Message:  fmt.Sprintf("tokscale launcher not executable: %s", resolved),
			ExitCode: 3,
		}
	}
	return resolved, nil
}

func isExecutableFile(path, goos string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if goos == "windows" {
		return true
	}
	return info.Mode()&0o111 != 0
}

func isNPXBinary(binPath string) bool {
	base := strings.ToLower(filepath.Base(binPath))
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	return stem == "npx"
}

func setEnv(env []string, key, val string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + val
			return env
		}
	}
	return append(env, prefix+val)
}

var semverRe = regexp.MustCompile(`\bv?(\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?)\b`)

func probeBinaryVersion(ctx context.Context, binPath string) string {
	pCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pCtx, binPath, "--version")
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		return ""
	}
	return ParseVersionOutput(string(out))
}

// ParseVersionOutput extracts a normalized version token from `<bin> --version` output.
func ParseVersionOutput(out string) string {
	if m := semverRe.FindStringSubmatch(out); len(m) >= 2 {
		return version.Normalize(m[1])
	}
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return ""
	}
	return version.Normalize(fields[len(fields)-1])
}
