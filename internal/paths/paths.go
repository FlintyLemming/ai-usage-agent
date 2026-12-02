package paths

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const AppDirName = "ai-usage-reporter"

// ConfigPath returns $XDG_CONFIG_HOME/ai-usage-reporter/config.json else ~/.config/ai-usage-reporter/config.json.
func ConfigPath() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, AppDirName, "config.json")
	}
	return filepath.Join(userHomeDir(), ".config", AppDirName, "config.json")
}

// StateDir returns $XDG_STATE_HOME/ai-usage-reporter else ~/.local/state/ai-usage-reporter.
func StateDir() string {
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, AppDirName)
	}
	return filepath.Join(userHomeDir(), ".local", "state", AppDirName)
}

// DataDir returns the managed binary data directory.
// If override is non-empty, override is returned directly.
// On Unix: $XDG_DATA_HOME/ai-usage-reporter else ~/.local/share/ai-usage-reporter.
// On Windows: %LOCALAPPDATA%\ai-usage-reporter else $XDG_DATA_HOME/ai-usage-reporter else ~/.local/share/ai-usage-reporter.
func DataDir(override string) string {
	return DataDirForOS(runtime.GOOS, override)
}

// DataDirForOS resolves the data directory for a specific GOOS (exported for tests).
func DataDirForOS(goos, override string) string {
	if strings.TrimSpace(override) != "" {
		return override
	}
	if goos == "windows" {
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			return filepath.Join(localAppData, AppDirName)
		}
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, AppDirName)
	}
	return filepath.Join(userHomeDir(), ".local", "share", AppDirName)
}

func userHomeDir() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	return "."
}

// AgentBinaryName returns "ai-usage-reporter.exe" on windows, else "ai-usage-reporter".
func AgentBinaryName(goos string) string {
	if goos == "windows" {
		return "ai-usage-reporter.exe"
	}
	return "ai-usage-reporter"
}

// TokscaleBinaryName returns "tokscale.exe" on windows, else "tokscale".
func TokscaleBinaryName(goos string) string {
	if goos == "windows" {
		return "tokscale.exe"
	}
	return "tokscale"
}

// VersionsDir returns <dataDir>/versions.
func VersionsDir(dataDir string) string {
	return filepath.Join(dataDir, "versions")
}

// StagingDir returns <dataDir>/staging.
func StagingDir(dataDir string) string {
	return filepath.Join(dataDir, "staging")
}

// AgentVersionDir returns <dataDir>/versions/agent-<ver>.
func AgentVersionDir(dataDir, ver string) string {
	return filepath.Join(dataDir, "versions", "agent-"+ver)
}

// TokscaleVersionDir returns <dataDir>/versions/tokscale-<ver>.
func TokscaleVersionDir(dataDir, ver string) string {
	return filepath.Join(dataDir, "versions", "tokscale-"+ver)
}

// ResolveCurrentAgent returns the managed agent binary path and version if present.
func ResolveCurrentAgent(dataDir, goos string) (binPath string, ver string, ok bool) {
	relDir, ok := readPointer(dataDir, goos, "current", "current.txt")
	if !ok {
		return "", "", false
	}
	base := filepath.Base(relDir)
	ver = strings.TrimPrefix(base, "agent-")
	if ver == base {
		ver = ""
	}
	candidate := filepath.Join(dataDir, filepath.FromSlash(relDir), AgentBinaryName(goos))
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate, ver, true
	}
	return "", ver, false
}

// ResolveCurrentTokscale returns the managed tokscale binary path and version if present.
func ResolveCurrentTokscale(dataDir, goos string) (binPath string, ver string, ok bool) {
	relDir, ok := readPointer(dataDir, goos, "tokscale-current", "tokscale-current.txt")
	if !ok {
		return "", "", false
	}
	base := filepath.Base(relDir)
	ver = strings.TrimPrefix(base, "tokscale-")
	if ver == base {
		ver = ""
	}
	candidate := filepath.Join(dataDir, filepath.FromSlash(relDir), "bin", TokscaleBinaryName(goos))
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate, ver, true
	}
	return "", ver, false
}

// StableAgentUnixPath returns <dataDir>/current/ai-usage-reporter.
func StableAgentUnixPath(dataDir string) string {
	return filepath.Join(dataDir, "current", "ai-usage-reporter")
}

func readPointer(dataDir, goos, linkName, txtName string) (string, bool) {
	if goos == "windows" {
		b, err := os.ReadFile(filepath.Join(dataDir, txtName))
		if err != nil {
			return "", false
		}
		line := strings.TrimSpace(string(b))
		if idx := strings.IndexAny(line, "\r\n"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			return "", false
		}
		norm := strings.ReplaceAll(line, "\\", "/")
		if !isSafeRelativePointer(norm) {
			return "", false
		}
		return norm, true
	}
	linkPath := filepath.Join(dataDir, linkName)
	target, err := os.Readlink(linkPath)
	if err != nil {
		return "", false
	}
	if filepath.IsAbs(target) {
		rel, err := filepath.Rel(dataDir, target)
		if err != nil {
			return "", false
		}
		target = rel
	}
	norm := filepath.ToSlash(filepath.Clean(target))
	if !isSafeRelativePointer(norm) {
		return "", false
	}
	return norm, true
}

func isSafeRelativePointer(slashPath string) bool {
	if slashPath == "" || strings.HasPrefix(slashPath, "/") || strings.Contains(slashPath, ":") {
		return false
	}
	cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(slashPath)))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return false
	}
	return true
}
