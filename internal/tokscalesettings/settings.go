package tokscalesettings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// LockedTimezone is the canonical IANA timezone enforced on tokscale's settings.json.
const LockedTimezone = "Asia/Shanghai"

// Options customizes tokscale settings path resolution for production or cross-OS tests.
type Options struct {
	GOOS      string
	HomeDir   string
	Env       func(string) string
	ConfigDir string
}

// ResolvePaths mirrors tokscale's config directory resolution and returns the primary
// settings.json path along with the legacy macOS fallback path (non-empty only on darwin
// when neither ConfigDir nor TOKSCALE_CONFIG_DIR overrides the config root).
func ResolvePaths(opts Options) (primary string, legacyMacOS string) {
	env := opts.Env
	if env == nil {
		env = os.Getenv
	}

	if dir := strings.TrimSpace(opts.ConfigDir); dir != "" {
		return filepath.Join(dir, "settings.json"), ""
	}
	if dir := env("TOKSCALE_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, "settings.json"), ""
	}

	goos := strings.ToLower(strings.TrimSpace(opts.GOOS))
	if goos == "" {
		goos = runtime.GOOS
	}

	homeExplicit := strings.TrimSpace(opts.HomeDir) != ""
	home := strings.TrimSpace(opts.HomeDir)
	if !homeExplicit {
		home = resolveHomeDir(goos, env, opts.Env == nil)
	}

	switch goos {
	case "darwin":
		primary = filepath.Join(home, ".config", "tokscale", "settings.json")
		legacyMacOS = filepath.Join(home, "Library", "Application Support", "tokscale", "settings.json")
		return primary, legacyMacOS
	case "windows":
		if homeExplicit {
			return filepath.Join(home, "AppData", "Roaming", "tokscale", "settings.json"), ""
		}
		if appData := env("APPDATA"); appData != "" {
			return filepath.Join(appData, "tokscale", "settings.json"), ""
		}
		if opts.Env == nil {
			if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
				return filepath.Join(cfgDir, "tokscale", "settings.json"), ""
			}
		}
		return filepath.Join(home, "AppData", "Roaming", "tokscale", "settings.json"), ""
	default:
		if !homeExplicit {
			if xdg := env("XDG_CONFIG_HOME"); strings.HasPrefix(xdg, "/") {
				return filepath.Join(xdg, "tokscale", "settings.json"), ""
			}
		}
		return filepath.Join(home, ".config", "tokscale", "settings.json"), ""
	}
}

func resolveHomeDir(goos string, env func(string) string, allowOSLookup bool) string {
	if goos == "windows" {
		if h := env("HOME"); isWindowsNativeAbs(h) {
			return h
		}
		if allowOSLookup {
			if h, err := os.UserHomeDir(); err == nil && h != "" {
				return h
			}
		}
		if h := env("USERPROFILE"); h != "" {
			return h
		}
		return "."
	}
	if h := env("HOME"); h != "" {
		return h
	}
	if allowOSLookup {
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			return h
		}
	}
	return "."
}

func isWindowsNativeAbs(p string) bool {
	if len(p) >= 3 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) &&
		p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		return true
	}
	return strings.HasPrefix(p, `\\`)
}

// EnsureShanghaiTimezone locks tokscale's scanner.bucketTimezone to Asia/Shanghai.
func EnsureShanghaiTimezone(opts Options) (changed bool, path string, err error) {
	return EnsureBucketTimezone(LockedTimezone, opts)
}

// EnsureBucketTimezone losslessly and atomically ensures scanner.bucketTimezone is set
// to timezone in tokscale's settings.json. Corrupt files are never overwritten.
func EnsureBucketTimezone(timezone string, opts Options) (changed bool, path string, err error) {
	tz := strings.TrimSpace(timezone)
	if tz == "" {
		return false, "", errors.New("bucket timezone must not be empty")
	}

	primary, legacyMacOS := ResolvePaths(opts)
	primaryExists := false
	sourcePath := primary
	var raw []byte
	hasData := false

	data, readErr := os.ReadFile(primary)
	switch {
	case readErr == nil:
		primaryExists = true
		raw = data
		hasData = true
	case errors.Is(readErr, os.ErrNotExist):
		if legacyMacOS != "" {
			legacyData, legacyErr := os.ReadFile(legacyMacOS)
			switch {
			case legacyErr == nil:
				sourcePath = legacyMacOS
				raw = legacyData
				hasData = true
			case errors.Is(legacyErr, os.ErrNotExist):
				// Fresh settings file.
			default:
				return false, primary, fmt.Errorf("read legacy tokscale settings %s: %w", legacyMacOS, legacyErr)
			}
		}
	default:
		return false, primary, fmt.Errorf("read tokscale settings %s: %w", primary, readErr)
	}

	root := make(map[string]json.RawMessage)
	if hasData {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return false, primary, fmt.Errorf("invalid tokscale settings %s: top-level must be a JSON object", sourcePath)
		}
		if err := json.Unmarshal(trimmed, &root); err != nil {
			return false, primary, fmt.Errorf("invalid tokscale settings %s: %w", sourcePath, err)
		}
	}

	scanner := make(map[string]json.RawMessage)
	if rawScanner, exists := root["scanner"]; exists {
		trimmed := bytes.TrimSpace(rawScanner)
		if !bytes.Equal(trimmed, []byte("null")) {
			if len(trimmed) == 0 || trimmed[0] != '{' {
				return false, primary, fmt.Errorf("invalid tokscale settings %s: scanner must be a JSON object", sourcePath)
			}
			if err := json.Unmarshal(trimmed, &scanner); err != nil {
				return false, primary, fmt.Errorf("invalid tokscale settings %s: scanner: %w", sourcePath, err)
			}
		}
	}

	if primaryExists {
		if rawTZ, exists := scanner["bucketTimezone"]; exists {
			var current string
			if json.Unmarshal(rawTZ, &current) == nil && current == tz {
				return false, primary, nil
			}
		}
	}

	encodedTZ, err := marshalRaw(tz)
	if err != nil {
		return false, primary, fmt.Errorf("marshal bucketTimezone: %w", err)
	}
	scanner["bucketTimezone"] = encodedTZ

	encodedScanner, err := marshalRaw(scanner)
	if err != nil {
		return false, primary, fmt.Errorf("marshal scanner settings: %w", err)
	}
	root["scanner"] = encodedScanner

	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(root); err != nil {
		return false, primary, fmt.Errorf("marshal tokscale settings: %w", err)
	}

	writeTarget := resolveWriteTarget(primary)
	if err := writeFileAtomic(writeTarget, out.Bytes()); err != nil {
		return false, primary, fmt.Errorf("write tokscale settings %s: %w", writeTarget, err)
	}
	return true, primary, nil
}

func marshalRaw(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}

func resolveWriteTarget(path string) string {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return path
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return path
	}
	targetInfo, err := os.Stat(resolved)
	if err != nil || targetInfo.IsDir() {
		return path
	}
	return resolved
}

func writeFileAtomic(path string, data []byte) error {
	mode := fs.FileMode(0o644)
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		mode = info.Mode().Perm()
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".settings.*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(mode); err != nil {
			_ = tmp.Close()
			return err
		}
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
