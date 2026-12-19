package installer

import (
	"bytes"
	"context"
	"embed"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/FlintyLemming/ai-usage-agent/internal/config"
	"github.com/FlintyLemming/ai-usage-agent/internal/paths"
	"github.com/FlintyLemming/ai-usage-agent/internal/state"
	"github.com/FlintyLemming/ai-usage-agent/internal/tokscalesettings"
	"github.com/FlintyLemming/ai-usage-agent/internal/version"
)

//go:embed templates/*
var templateFS embed.FS

const (
	LaunchdLabel      = "ai.usage-reporter.agent"
	StartInterval     = 300
	TaskName          = "AIUsageReporter"
	UnitSchemaVersion = 1
)

// CommandRunner runs an OS command (injectable for tests).
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

func defaultCommandRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.CombinedOutput()
}

// EnrollRequest is sent to POST <server-url>/api/agent/enroll.
type EnrollRequest struct {
	Token    string `json:"token"`
	Hostname string `json:"hostname,omitempty"`
	Platform string `json:"platform,omitempty"`
	SourceID string `json:"source_id,omitempty"`
}

// EnrollResponse is returned by POST <server-url>/api/agent/enroll.
type EnrollResponse struct {
	InsightURL  string  `json:"insight_url"`
	AuthToken   *string `json:"auth_token"`
	SourceID    string  `json:"source_id"`
	ManifestURL string  `json:"manifest_url"`
	AutoUpdate  *bool   `json:"auto_update"`
}

// InstallOptions controls the install subcommand behavior.
type InstallOptions struct {
	ConfigPath   string
	StateDir     string
	DataDir      string
	HomeDir      string
	Platform     string // "darwin", "linux", "windows" (defaults to runtime.GOOS)
	Arch         string // defaults to runtime.GOARCH
	Hostname     string
	BinaryPath   string // fallback executable path if managed current does not exist yet
	EnrollToken  string
	ReEnroll     bool
	ServerURL    string
	InsightURL   string
	SourceID     string
	AuthToken    string
	HasAuthToken bool
	ManifestURL  string
	NoAutoUpdate bool
	Activate     bool
	HTTPClient   *http.Client
	RunCmd       CommandRunner
	UID          string // optional override for macOS launchctl gui/<uid>
}

// InstallResult reports written files, activation status, and manual hints.
type InstallResult struct {
	ConfigPath   string
	Platform     string
	DataDir      string
	PlistPath    string
	ServicePath  string
	TimerPath    string
	TaskXMLPath  string
	TaskBatPath  string
	TaskVBSPath  string
	Activated    bool
	Enrolled     bool
	ConfigExists bool
	Hints        []string
}

// UninstallOptions controls uninstall behavior.
type UninstallOptions struct {
	ConfigPath string
	StateDir   string
	DataDir    string
	HomeDir    string
	Platform   string
	Purge      bool
	RunCmd     CommandRunner
	UID        string
}

// Enroll exchanges a short-lived enrollment token for agent configuration.
func Enroll(ctx context.Context, serverURL string, enrollment EnrollRequest, client *http.Client) (*EnrollResponse, error) {
	base := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if base == "" {
		return nil, errors.New("--server-url is required with --enroll")
	}
	if strings.TrimSpace(enrollment.Token) == "" {
		return nil, errors.New("--enroll token cannot be empty")
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	body, err := json.Marshal(enrollment)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	url := base + "/api/agent/enroll"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", version.UserAgent())

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("enroll request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(respBody))
		if msg != "" {
			return nil, fmt.Errorf("enrollment failed (HTTP %d): %s", resp.StatusCode, msg)
		}
		return nil, fmt.Errorf("enrollment failed (HTTP %d)", resp.StatusCode)
	}

	var out EnrollResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, fmt.Errorf("invalid enrollment response JSON: %w", err)
	}
	if strings.TrimSpace(out.InsightURL) == "" {
		out.InsightURL = base
	}
	if strings.TrimSpace(out.SourceID) == "" {
		out.SourceID = enrollment.Hostname
	}
	return &out, nil
}

// Install configures config.json, writes OS scheduler units, and optionally activates them.
func Install(ctx context.Context, opts InstallOptions) (*InstallResult, error) {
	plat := strings.ToLower(opts.Platform)
	if plat == "" {
		plat = runtime.GOOS
	}
	arch := opts.Arch
	if arch == "" {
		arch = runtime.GOARCH
	}
	fullPlatform := plat + "-" + arch

	host := opts.Hostname
	if host == "" {
		h, err := os.Hostname()
		if err != nil || h == "" {
			h = "unknown-host"
		}
		host = h
	}

	cfgPath := opts.ConfigPath
	if cfgPath == "" {
		cfgPath = paths.ConfigPath()
	}
	stateDir := opts.StateDir
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	homeDir := opts.HomeDir
	if homeDir == "" {
		homeDir = resolveHomeDir()
	}

	res := &InstallResult{
		ConfigPath: cfgPath,
		Platform:   plat,
	}

	var cfg *config.Config
	hasDirectFlags := opts.InsightURL != "" || opts.SourceID != "" || opts.HasAuthToken || opts.ManifestURL != "" || opts.NoAutoUpdate
	if opts.ReEnroll && opts.EnrollToken == "" {
		return nil, errors.New("--re-enroll requires --enroll")
	}
	lock, err := state.AcquireUpdateLock(stateDir)
	if err != nil {
		return nil, fmt.Errorf("acquire installer lock: %w", err)
	}
	defer lock.Release()

	switch {
	case opts.EnrollToken != "":
		sourceID := opts.SourceID
		if _, err := os.Lstat(cfgPath); err == nil {
			if !opts.ReEnroll {
				return nil, fmt.Errorf("agent config already exists at %s. Use ai-usage-reporter update to upgrade, or install --enroll <token> --re-enroll to renew enrollment", cfgPath)
			}
			existing, err := config.Load(cfgPath)
			if err != nil {
				return nil, fmt.Errorf("read existing config before re-enrollment: %w", err)
			}
			cfg = existing
			if sourceID == "" && !(strings.HasPrefix(existing.SourceID, "<") && strings.HasSuffix(existing.SourceID, ">")) {
				sourceID = existing.SourceID
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("check for existing config: %w", err)
		}

		serverURL := opts.ServerURL
		if serverURL == "" {
			serverURL = opts.InsightURL
		}
		enrollment := EnrollRequest{
			Token:    opts.EnrollToken,
			Hostname: host,
			Platform: fullPlatform,
			SourceID: sourceID,
		}
		enrolled, err := Enroll(ctx, serverURL, enrollment, opts.HTTPClient)
		if err != nil {
			return nil, err
		}
		res.Enrolled = true

		if cfg == nil {
			autoUpdate := enrolled.AutoUpdate
			if autoUpdate == nil {
				autoUpdate = config.BoolPtr(true)
			}
			cfg = &config.Config{
				AutoUpdate:            autoUpdate,
				LookbackDays:          config.DefaultLookbackDays,
				EventLookbackDays:     config.DefaultEventLookbackDays,
				RequestTimeoutSeconds: config.DefaultRequestTimeoutSeconds,
			}
		}
		if opts.NoAutoUpdate {
			cfg.AutoUpdate = config.BoolPtr(false)
		}
		if sourceID == "" {
			sourceID = enrolled.SourceID
		}
		cfg.SourceID = sourceID
		cfg.InsightURL = enrolled.InsightURL
		cfg.AuthToken = enrolled.AuthToken
		cfg.ManifestURL = enrolled.ManifestURL
		if opts.ManifestURL != "" {
			cfg.ManifestURL = opts.ManifestURL
		}
		if opts.DataDir != "" {
			cfg.DataDir = opts.DataDir
		}
		if err := config.Write(cfgPath, cfg); err != nil {
			return nil, err
		}

	case hasDirectFlags:
		if existing, err := config.Load(cfgPath); err == nil {
			cfg = existing
		} else {
			cfg = &config.Config{
				SourceID:              host,
				InsightURL:            "http://127.0.0.1:8765",
				AutoUpdate:            config.BoolPtr(true),
				LookbackDays:          config.DefaultLookbackDays,
				EventLookbackDays:     config.DefaultEventLookbackDays,
				RequestTimeoutSeconds: config.DefaultRequestTimeoutSeconds,
			}
		}
		if opts.InsightURL != "" {
			cfg.InsightURL = opts.InsightURL
		}
		if opts.SourceID != "" {
			cfg.SourceID = opts.SourceID
		}
		if opts.HasAuthToken {
			if opts.AuthToken == "" {
				cfg.AuthToken = nil
			} else {
				cfg.AuthToken = config.StringPtr(opts.AuthToken)
			}
		}
		if opts.ManifestURL != "" {
			cfg.ManifestURL = opts.ManifestURL
		}
		if opts.NoAutoUpdate {
			cfg.AutoUpdate = config.BoolPtr(false)
		}
		if opts.DataDir != "" {
			cfg.DataDir = opts.DataDir
		}
		if err := config.Write(cfgPath, cfg); err != nil {
			return nil, err
		}

	default:
		if _, err := os.Stat(cfgPath); err == nil {
			res.ConfigExists = true
			if existing, err := config.Load(cfgPath); err == nil {
				cfg = existing
			}
		} else {
			if err := config.WriteTemplate(cfgPath, host); err != nil {
				return nil, err
			}
		}
	}

	dataDir := opts.DataDir
	if dataDir == "" {
		if cfg != nil && cfg.DataDir != "" {
			dataDir = cfg.DataDir
		} else {
			dataDir = paths.DataDirForOS(plat, "")
		}
	}
	res.DataDir = dataDir

	fallbackBin := opts.BinaryPath
	if fallbackBin == "" {
		if exe, err := os.Executable(); err == nil {
			fallbackBin = exe
		}
	}

	if _, _, err := tokscalesettings.EnsureShanghaiTimezone(tokscalesettings.Options{
		GOOS:    plat,
		HomeDir: opts.HomeDir,
	}); err != nil {
		return nil, fmt.Errorf("lock tokscale timezone: %w", err)
	}

	if err := writeUnitFiles(plat, homeDir, stateDir, dataDir, cfgPath, fallbackBin, res); err != nil {
		return nil, err
	}

	_, _ = state.Update(stateDir, func(s *state.State) {
		s.UnitSchemaVersion = UnitSchemaVersion
	})

	if opts.Activate {
		runCmd := opts.RunCmd
		if runCmd == nil {
			runCmd = defaultCommandRunner
		}
		if err := activateScheduler(ctx, plat, res, opts.UID, runCmd); err != nil {
			return res, err
		}
		res.Activated = true
	}

	return res, nil
}

// RefreshUnitsIfNeeded idempotently re-renders OS scheduler units when UnitSchemaVersion advances.
func RefreshUnitsIfNeeded(cfgPath, stateDir, dataDir string) error {
	st := state.Read(stateDir)
	if st.UnitSchemaVersion == 0 || st.UnitSchemaVersion >= UnitSchemaVersion {
		return nil
	}
	plat := runtime.GOOS
	if plat != "darwin" && plat != "linux" && plat != "windows" {
		return nil
	}
	fallbackBin, _ := os.Executable()
	res := &InstallResult{ConfigPath: cfgPath, Platform: plat, DataDir: dataDir}
	if err := writeUnitFiles(plat, resolveHomeDir(), stateDir, dataDir, cfgPath, fallbackBin, res); err != nil {
		return err
	}
	_, err := state.Update(stateDir, func(s *state.State) {
		s.UnitSchemaVersion = UnitSchemaVersion
	})
	return err
}

func writeUnitFiles(plat, homeDir, stateDir, dataDir, cfgPath, fallbackBin string, res *InstallResult) error {
	switch plat {
	case "darwin":
		binPath := resolveStableUnixBinary(dataDir, fallbackBin)
		reporterCmd := []string{binPath, "run", "--config", cfgPath}
		logPath := filepath.Join(stateDir, "launchd.log")
		content, err := RenderLaunchdPlist(reporterCmd, logPath)
		if err != nil {
			return err
		}
		plistPath := launchdPlistPath(homeDir)
		if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(plistPath, []byte(content), 0o644); err != nil {
			return err
		}
		res.PlistPath = plistPath
		res.Hints = append(res.Hints, fmt.Sprintf("launchctl bootstrap gui/$(id -u) %s  (fallback: launchctl load %s)", plistPath, plistPath))
		return nil

	case "linux":
		binPath := resolveStableUnixBinary(dataDir, fallbackBin)
		reporterCmd := []string{binPath, "run", "--config", cfgPath}
		svcContent, err := RenderSystemdService(reporterCmd)
		if err != nil {
			return err
		}
		tmrBytes, err := templateFS.ReadFile("templates/systemd.timer")
		if err != nil {
			return err
		}
		unitDir := systemdUnitDir(homeDir)
		if err := os.MkdirAll(unitDir, 0o755); err != nil {
			return err
		}
		svcPath := filepath.Join(unitDir, "ai-usage-reporter.service")
		tmrPath := filepath.Join(unitDir, "ai-usage-reporter.timer")
		if err := os.WriteFile(svcPath, []byte(svcContent), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(tmrPath, tmrBytes, 0o644); err != nil {
			return err
		}
		res.ServicePath = svcPath
		res.TimerPath = tmrPath
		res.Hints = append(res.Hints,
			"systemctl --user daemon-reload && systemctl --user enable --now ai-usage-reporter.timer",
			"loginctl enable-linger $USER  (if you want it to run while logged out)",
		)
		return nil

	case "windows":
		if err := os.MkdirAll(stateDir, 0o755); err != nil {
			return err
		}
		logPath := filepath.Join(stateDir, "run.log")
		batPath := filepath.Join(stateDir, "run-reporter.bat")
		vbsPath := filepath.Join(stateDir, "run-reporter.vbs")
		xmlPath := filepath.Join(stateDir, "ai-usage-reporter-task.xml")

		batContent, err := RenderWindowsBat(dataDir, fallbackBin, cfgPath, logPath)
		if err != nil {
			return err
		}
		vbsContent, err := RenderWindowsVBS(batPath)
		if err != nil {
			return err
		}
		xmlContent, err := RenderWindowsTaskXML(vbsPath)
		if err != nil {
			return err
		}

		if err := os.WriteFile(batPath, []byte(batContent), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(vbsPath, []byte(vbsContent), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(xmlPath, EncodeUTF16LEWithBOM(xmlContent), 0o644); err != nil {
			return err
		}
		res.TaskBatPath = batPath
		res.TaskVBSPath = vbsPath
		res.TaskXMLPath = xmlPath
		res.Hints = append(res.Hints,
			fmt.Sprintf(`schtasks.exe /Create /TN "%s" /XML "%s" /F`, TaskName, xmlPath),
			fmt.Sprintf(`schtasks.exe /Run /TN "%s"`, TaskName),
		)
		return nil

	default:
		return fmt.Errorf("unsupported platform: %s", plat)
	}
}

func resolveStableUnixBinary(dataDir, fallbackBin string) string {
	stable := paths.StableAgentUnixPath(dataDir)
	if _, err := os.Stat(stable); err == nil {
		return stable
	}
	if _, err := os.Lstat(filepath.Join(dataDir, "current")); err == nil {
		return stable
	}
	if fallbackBin != "" {
		return fallbackBin
	}
	return stable
}

// RenderLaunchdPlist renders launchd.plist with XML-escaped ProgramArguments and log path.
func RenderLaunchdPlist(reporterCmd []string, logPath string) (string, error) {
	raw, err := templateFS.ReadFile("templates/launchd.plist")
	if err != nil {
		return "", err
	}
	var lines []string
	for _, arg := range reporterCmd {
		lines = append(lines, "        <string>"+xmlEscape(arg)+"</string>")
	}
	text := string(raw)
	text = strings.ReplaceAll(text, "<!-- REPORTER_CMD -->", strings.Join(lines, "\n"))
	text = strings.ReplaceAll(text, "STATE_LOG_PATH", xmlEscape(logPath))
	return text, nil
}

// RenderSystemdService renders systemd.service with properly quoted ExecStart arguments.
func RenderSystemdService(reporterCmd []string) (string, error) {
	raw, err := templateFS.ReadFile("templates/systemd.service")
	if err != nil {
		return "", err
	}
	quoted := make([]string, len(reporterCmd))
	for i, arg := range reporterCmd {
		quoted[i] = SystemdQuoteArg(arg)
	}
	return strings.ReplaceAll(string(raw), "REPORTER_CMD", strings.Join(quoted, " ")), nil
}

// SystemdQuoteArg quotes an argument for systemd ExecStart= when it contains
// whitespace or special characters, and escapes % specifiers as %%.
func SystemdQuoteArg(s string) string {
	s = strings.ReplaceAll(s, "%", "%%")
	needsQuote := s == "" || strings.ContainsAny(s, " \t\n\r\"'\\;$")
	if !needsQuote {
		return s
	}
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

// RenderWindowsBat renders run-reporter.bat reading <data_dir>\current.txt with fallback.
func RenderWindowsBat(dataDir, fallbackBin, cfgPath, logPath string) (string, error) {
	raw, err := templateFS.ReadFile("templates/run-reporter.bat")
	if err != nil {
		return "", err
	}
	text := string(raw)
	text = strings.ReplaceAll(text, "__DATA_DIR__", dataDir)
	text = strings.ReplaceAll(text, "__FALLBACK_BIN__", fallbackBin)
	text = strings.ReplaceAll(text, "__CONFIG_PATH__", cfgPath)
	text = strings.ReplaceAll(text, "__LOG_PATH__", logPath)
	return normalizeCRLF(text), nil
}

// RenderWindowsVBS renders run-reporter.vbs to launch the .bat hidden.
func RenderWindowsVBS(batPath string) (string, error) {
	raw, err := templateFS.ReadFile("templates/run-reporter.vbs")
	if err != nil {
		return "", err
	}
	text := strings.ReplaceAll(string(raw), "__BAT_PATH__", batPath)
	return normalizeCRLF(text), nil
}

// RenderWindowsTaskXML renders scheduled-task.xml pointing to wscript.exe + vbs wrapper.
func RenderWindowsTaskXML(vbsPath string) (string, error) {
	raw, err := templateFS.ReadFile("templates/scheduled-task.xml")
	if err != nil {
		return "", err
	}
	text := string(raw)
	text = strings.ReplaceAll(text, "REPORTER_COMMAND", "wscript.exe")
	text = strings.ReplaceAll(text, "REPORTER_ARGUMENTS", xmlEscape(`"`+vbsPath+`"`))
	return text, nil
}

// EncodeUTF16LEWithBOM encodes s as UTF-16LE prefixed with a BOM (required by schtasks.exe).
func EncodeUTF16LEWithBOM(s string) []byte {
	units := utf16.Encode([]rune(s))
	out := make([]byte, 2+len(units)*2)
	out[0] = 0xFF
	out[1] = 0xFE
	for i, u := range units {
		binary.LittleEndian.PutUint16(out[2+i*2:], u)
	}
	return out
}

func activateScheduler(ctx context.Context, plat string, res *InstallResult, uidOverride string, runCmd CommandRunner) error {
	switch plat {
	case "darwin":
		uid := uidOverride
		if uid == "" {
			uid = strconv.Itoa(os.Getuid())
		}
		domain := "gui/" + uid
		// Best-effort bootout of any existing job before bootstrap.
		_, _ = runCmd(ctx, "launchctl", "bootout", domain+"/"+LaunchdLabel)
		if out, err := runCmd(ctx, "launchctl", "bootstrap", domain, res.PlistPath); err != nil {
			// Fallback to legacy load if bootstrap fails on older macOS contexts.
			if out2, err2 := runCmd(ctx, "launchctl", "load", "-w", res.PlistPath); err2 != nil {
				return fmt.Errorf("launchctl bootstrap failed: %v (%s); fallback load failed: %v (%s)",
					err, strings.TrimSpace(string(out)), err2, strings.TrimSpace(string(out2)))
			}
		}
		return nil

	case "linux":
		if out, err := runCmd(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			return fmt.Errorf("systemctl --user daemon-reload failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		if out, err := runCmd(ctx, "systemctl", "--user", "enable", "--now", "ai-usage-reporter.timer"); err != nil {
			return fmt.Errorf("systemctl --user enable --now failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil

	case "windows":
		if out, err := runCmd(ctx, "schtasks.exe", "/Create", "/F", "/TN", TaskName, "/XML", res.TaskXMLPath); err != nil {
			return fmt.Errorf("schtasks.exe /Create failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil

	default:
		return fmt.Errorf("unsupported platform: %s", plat)
	}
}

// Uninstall disables/unloads active OS scheduler entries, removes unit files,
// and when Purge is true also removes config, state, and data directories.
func Uninstall(ctx context.Context, opts UninstallOptions) error {
	plat := strings.ToLower(opts.Platform)
	if plat == "" {
		plat = runtime.GOOS
	}
	homeDir := opts.HomeDir
	if homeDir == "" {
		homeDir = resolveHomeDir()
	}
	cfgPath := opts.ConfigPath
	if cfgPath == "" {
		cfgPath = paths.ConfigPath()
	}
	stateDir := opts.StateDir
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	dataDir := opts.DataDir
	if dataDir == "" {
		if cfg, err := config.Load(cfgPath); err == nil && cfg.DataDir != "" {
			dataDir = cfg.DataDir
		} else {
			dataDir = paths.DataDirForOS(plat, "")
		}
	}
	runCmd := opts.RunCmd
	if runCmd == nil {
		runCmd = defaultCommandRunner
	}

	switch plat {
	case "darwin":
		plist := launchdPlistPath(homeDir)
		uid := opts.UID
		if uid == "" {
			uid = strconv.Itoa(os.Getuid())
		}
		_, _ = runCmd(ctx, "launchctl", "bootout", "gui/"+uid+"/"+LaunchdLabel)
		_, _ = runCmd(ctx, "launchctl", "unload", plist)
		_ = removeIfExists(plist)

	case "linux":
		_, _ = runCmd(ctx, "systemctl", "--user", "disable", "--now", "ai-usage-reporter.timer")
		unitDir := systemdUnitDir(homeDir)
		_ = removeIfExists(filepath.Join(unitDir, "ai-usage-reporter.timer"))
		_ = removeIfExists(filepath.Join(unitDir, "ai-usage-reporter.service"))
		_, _ = runCmd(ctx, "systemctl", "--user", "daemon-reload")

	case "windows":
		_, _ = runCmd(ctx, "schtasks.exe", "/Delete", "/TN", TaskName, "/F")
		_ = removeIfExists(filepath.Join(stateDir, "ai-usage-reporter-task.xml"))
		_ = removeIfExists(filepath.Join(stateDir, "run-reporter.bat"))
		_ = removeIfExists(filepath.Join(stateDir, "run-reporter.vbs"))

	default:
		return fmt.Errorf("unsupported platform: %s", plat)
	}

	if opts.Purge {
		_ = removeIfExists(cfgPath)
		cfgDir := filepath.Dir(cfgPath)
		if filepath.Base(cfgDir) == paths.AppDirName {
			_ = os.RemoveAll(cfgDir)
		}
		_ = os.RemoveAll(stateDir)
		_ = os.RemoveAll(dataDir)
	}

	return nil
}

func launchdPlistPath(homeDir string) string {
	return filepath.Join(homeDir, "Library", "LaunchAgents", "ai-usage-reporter.plist")
}

func systemdUnitDir(homeDir string) string {
	return filepath.Join(homeDir, ".config", "systemd", "user")
}

func resolveHomeDir() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	return "."
}

func removeIfExists(path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func normalizeCRLF(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\n", "\r\n")
}
