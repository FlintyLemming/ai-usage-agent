package tokscalesettings

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestResolvePathsCrossPlatform(t *testing.T) {
	t.Run("explicit ConfigDir wins over env and skips legacy", func(t *testing.T) {
		primary, legacy := ResolvePaths(Options{
			GOOS:      "darwin",
			HomeDir:   "/Users/alice",
			ConfigDir: "/custom/tokscale",
			Env: func(k string) string {
				if k == "TOKSCALE_CONFIG_DIR" {
					return "/env/tokscale"
				}
				return ""
			},
		})
		if primary != filepath.Join("/custom/tokscale", "settings.json") {
			t.Fatalf("primary = %q", primary)
		}
		if legacy != "" {
			t.Fatalf("expected empty legacy when ConfigDir set, got %q", legacy)
		}
	})

	t.Run("TOKSCALE_CONFIG_DIR env wins and skips legacy", func(t *testing.T) {
		primary, legacy := ResolvePaths(Options{
			GOOS:    "darwin",
			HomeDir: "/Users/alice",
			Env: func(k string) string {
				if k == "TOKSCALE_CONFIG_DIR" {
					return "/env/tokscale"
				}
				return ""
			},
		})
		if primary != filepath.Join("/env/tokscale", "settings.json") {
			t.Fatalf("primary = %q", primary)
		}
		if legacy != "" {
			t.Fatalf("expected empty legacy when TOKSCALE_CONFIG_DIR set, got %q", legacy)
		}
	})

	t.Run("darwin uses ~/.config/tokscale and legacy Application Support", func(t *testing.T) {
		primary, legacy := ResolvePaths(Options{
			GOOS:    "darwin",
			HomeDir: "/Users/alice",
			Env:     func(string) string { return "" },
		})
		wantPrimary := filepath.Join("/Users/alice", ".config", "tokscale", "settings.json")
		wantLegacy := filepath.Join("/Users/alice", "Library", "Application Support", "tokscale", "settings.json")
		if primary != wantPrimary {
			t.Errorf("primary = %q, want %q", primary, wantPrimary)
		}
		if legacy != wantLegacy {
			t.Errorf("legacy = %q, want %q", legacy, wantLegacy)
		}
	})

	t.Run("windows uses APPDATA when HomeDir unset", func(t *testing.T) {
		primary, legacy := ResolvePaths(Options{
			GOOS: "windows",
			Env: func(k string) string {
				if k == "APPDATA" {
					return `C:\Users\Alice\AppData\Roaming`
				}
				return ""
			},
		})
		wantPrimary := filepath.Join(`C:\Users\Alice\AppData\Roaming`, "tokscale", "settings.json")
		if primary != wantPrimary {
			t.Errorf("primary = %q, want %q", primary, wantPrimary)
		}
		if legacy != "" {
			t.Errorf("legacy = %q, want empty", legacy)
		}
	})

	t.Run("windows uses explicit HomeDir over APPDATA", func(t *testing.T) {
		primary, legacy := ResolvePaths(Options{
			GOOS:    "windows",
			HomeDir: `C:\TempHome`,
			Env: func(k string) string {
				if k == "APPDATA" {
					return `C:\Users\Alice\AppData\Roaming`
				}
				return ""
			},
		})
		wantPrimary := filepath.Join(`C:\TempHome`, "AppData", "Roaming", "tokscale", "settings.json")
		if primary != wantPrimary {
			t.Errorf("primary = %q, want %q", primary, wantPrimary)
		}
		if legacy != "" {
			t.Errorf("legacy = %q, want empty", legacy)
		}
	})

	t.Run("linux honors absolute XDG_CONFIG_HOME when HomeDir unset", func(t *testing.T) {
		primary, legacy := ResolvePaths(Options{
			GOOS: "linux",
			Env: func(k string) string {
				switch k {
				case "XDG_CONFIG_HOME":
					return "/xdg/config"
				case "HOME":
					return "/home/alice"
				default:
					return ""
				}
			},
		})
		wantPrimary := filepath.Join("/xdg/config", "tokscale", "settings.json")
		if primary != wantPrimary {
			t.Errorf("primary = %q, want %q", primary, wantPrimary)
		}
		if legacy != "" {
			t.Errorf("legacy = %q, want empty", legacy)
		}
	})

	t.Run("linux ignores relative XDG_CONFIG_HOME", func(t *testing.T) {
		primary, _ := ResolvePaths(Options{
			GOOS: "linux",
			Env: func(k string) string {
				switch k {
				case "XDG_CONFIG_HOME":
					return "relative/cfg"
				case "HOME":
					return "/home/alice"
				default:
					return ""
				}
			},
		})
		wantPrimary := filepath.Join("/home/alice", ".config", "tokscale", "settings.json")
		if primary != wantPrimary {
			t.Errorf("primary = %q, want %q", primary, wantPrimary)
		}
	})

	t.Run("linux explicit HomeDir ignores ambient XDG_CONFIG_HOME", func(t *testing.T) {
		primary, _ := ResolvePaths(Options{
			GOOS:    "linux",
			HomeDir: "/tmp/test-home",
			Env: func(k string) string {
				if k == "XDG_CONFIG_HOME" {
					return "/xdg/config"
				}
				return ""
			},
		})
		wantPrimary := filepath.Join("/tmp/test-home", ".config", "tokscale", "settings.json")
		if primary != wantPrimary {
			t.Errorf("primary = %q, want %q", primary, wantPrimary)
		}
	})
}

func TestEnsureShanghaiTimezoneCreatesMissingFile(t *testing.T) {
	cfgDir := filepath.Join(t.TempDir(), "nested", "tokscale")
	changed, path, err := EnsureShanghaiTimezone(Options{ConfigDir: cfgDir})
	if err != nil {
		t.Fatalf("EnsureShanghaiTimezone failed: %v", err)
	}
	if !changed {
		t.Fatalf("expected changed=true for newly created file")
	}
	wantPath := filepath.Join(cfgDir, "settings.json")
	if path != wantPath {
		t.Fatalf("path = %q, want %q", path, wantPath)
	}
	raw, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("read written settings.json: %v", err)
	}
	var doc struct {
		Scanner struct {
			BucketTimezone string `json:"bucketTimezone"`
		} `json:"scanner"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal written json: %v", err)
	}
	if doc.Scanner.BucketTimezone != LockedTimezone {
		t.Fatalf("bucketTimezone = %q, want %q", doc.Scanner.BucketTimezone, LockedTimezone)
	}
}

func TestEnsureShanghaiTimezoneUpdatesAndPreservesAllOtherFields(t *testing.T) {
	cfgDir := t.TempDir()
	settingsPath := filepath.Join(cfgDir, "settings.json")
	initial := `{
  "colorPalette": "blue",
  "autoRefreshMs": 60000,
  "scanner": {
    "opencodeDbPaths": ["/data/opencode.db"],
    "extraScanPaths": {
      "claude": ["/extra/claude"]
    },
    "bucketTimezone": "Asia/Tokyo"
  },
  "modelAliases": {
    "a": "b"
  },
  "autosubmit": {
    "enabled": false,
    "intervalMinutes": 1440
  },
  "customKeep": 9007199254740993
}
`
	if err := os.WriteFile(settingsPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	changed, path, err := EnsureShanghaiTimezone(Options{ConfigDir: cfgDir})
	if err != nil {
		t.Fatalf("EnsureShanghaiTimezone failed: %v", err)
	}
	if !changed || path != settingsPath {
		t.Fatalf("changed=%v path=%q, want true %q", changed, path, settingsPath)
	}

	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var parsed map[string]any
	if err := dec.Decode(&parsed); err != nil {
		t.Fatalf("decode updated json: %v", err)
	}

	if parsed["colorPalette"] != "blue" {
		t.Errorf("colorPalette = %v", parsed["colorPalette"])
	}
	if num, ok := parsed["customKeep"].(json.Number); !ok || num.String() != "9007199254740993" {
		t.Errorf("customKeep lost precision or missing: %#v", parsed["customKeep"])
	}
	scanner, ok := parsed["scanner"].(map[string]any)
	if !ok {
		t.Fatalf("scanner not object: %#v", parsed["scanner"])
	}
	if scanner["bucketTimezone"] != "Asia/Shanghai" {
		t.Errorf("bucketTimezone = %v, want Asia/Shanghai", scanner["bucketTimezone"])
	}
	pathsVal, ok := scanner["opencodeDbPaths"].([]any)
	if !ok || len(pathsVal) != 1 || pathsVal[0] != "/data/opencode.db" {
		t.Errorf("opencodeDbPaths = %#v", scanner["opencodeDbPaths"])
	}
	extra, ok := scanner["extraScanPaths"].(map[string]any)
	if !ok || extra["claude"] == nil {
		t.Errorf("extraScanPaths = %#v", scanner["extraScanPaths"])
	}
	if aliases, ok := parsed["modelAliases"].(map[string]any); !ok || aliases["a"] != "b" {
		t.Errorf("modelAliases = %#v", parsed["modelAliases"])
	}
}

func TestEnsureShanghaiTimezoneHandlesNullScanner(t *testing.T) {
	cfgDir := t.TempDir()
	settingsPath := filepath.Join(cfgDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"colorPalette":"blue","scanner":null}`), 0o644); err != nil {
		t.Fatal(err)
	}

	changed, _, err := EnsureShanghaiTimezone(Options{ConfigDir: cfgDir})
	if err != nil {
		t.Fatalf("EnsureShanghaiTimezone failed: %v", err)
	}
	if !changed {
		t.Fatalf("expected changed=true")
	}

	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["colorPalette"] != "blue" {
		t.Errorf("colorPalette = %v", doc["colorPalette"])
	}
	scanner := doc["scanner"].(map[string]any)
	if scanner["bucketTimezone"] != "Asia/Shanghai" {
		t.Errorf("bucketTimezone = %v", scanner["bucketTimezone"])
	}
}

func TestEnsureShanghaiTimezoneNoOpWhenAlreadyLocked(t *testing.T) {
	cfgDir := t.TempDir()
	settingsPath := filepath.Join(cfgDir, "settings.json")
	original := []byte(`{"colorPalette":"blue","scanner":{"bucketTimezone":"Asia/Shanghai"}}`)
	if err := os.WriteFile(settingsPath, original, 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(settingsPath, past, past); err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(settingsPath)
	if err != nil {
		t.Fatal(err)
	}

	changed, path, err := EnsureShanghaiTimezone(Options{ConfigDir: cfgDir})
	if err != nil {
		t.Fatalf("EnsureShanghaiTimezone failed: %v", err)
	}
	if changed {
		t.Fatalf("expected changed=false when already Asia/Shanghai")
	}
	if path != settingsPath {
		t.Fatalf("path = %q, want %q", path, settingsPath)
	}

	afterBytes, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterBytes, original) {
		t.Fatalf("file content changed on no-op: got %q", afterBytes)
	}
	afterInfo, err := os.Stat(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatalf("mtime changed on no-op: before=%v after=%v", beforeInfo.ModTime(), afterInfo.ModTime())
	}
}

func TestEnsureShanghaiTimezoneRefusesCorruptFiles(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"invalid_json", `{broken`},
		{"array_root", `["not", "an", "object"]`},
		{"null_root", `null`},
		{"non_object_scanner", `{"scanner":"oops"}`},
		{"array_scanner", `{"scanner":[]}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgDir := t.TempDir()
			settingsPath := filepath.Join(cfgDir, "settings.json")
			if err := os.WriteFile(settingsPath, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}

			changed, _, err := EnsureShanghaiTimezone(Options{ConfigDir: cfgDir})
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if changed {
				t.Fatalf("expected changed=false on error")
			}

			after, readErr := os.ReadFile(settingsPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(after) != tc.body {
				t.Fatalf("corrupt file was modified: got %q, want %q", string(after), tc.body)
			}
		})
	}
}

func TestEnsureShanghaiTimezoneMacOSLegacyFallback(t *testing.T) {
	t.Run("migrates valid legacy settings into primary path", func(t *testing.T) {
		home := t.TempDir()
		legacyPath := filepath.Join(home, "Library", "Application Support", "tokscale", "settings.json")
		if err := os.MkdirAll(filepath.Dir(legacyPath), 0o755); err != nil {
			t.Fatal(err)
		}
		legacyJSON := `{"colorPalette":"purple","scanner":{"opencodeDbPaths":["/x"],"bucketTimezone":"Asia/Tokyo"}}`
		if err := os.WriteFile(legacyPath, []byte(legacyJSON), 0o644); err != nil {
			t.Fatal(err)
		}

		changed, primaryPath, err := EnsureShanghaiTimezone(Options{
			GOOS:    "darwin",
			HomeDir: home,
			Env:     func(string) string { return "" },
		})
		if err != nil {
			t.Fatalf("EnsureShanghaiTimezone failed: %v", err)
		}
		if !changed {
			t.Fatalf("expected changed=true when migrating legacy file")
		}
		wantPrimary := filepath.Join(home, ".config", "tokscale", "settings.json")
		if primaryPath != wantPrimary {
			t.Fatalf("primaryPath = %q, want %q", primaryPath, wantPrimary)
		}

		raw, err := os.ReadFile(wantPrimary)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if doc["colorPalette"] != "purple" {
			t.Errorf("colorPalette = %v, want purple", doc["colorPalette"])
		}
		scanner := doc["scanner"].(map[string]any)
		if scanner["bucketTimezone"] != "Asia/Shanghai" {
			t.Errorf("bucketTimezone = %v, want Asia/Shanghai", scanner["bucketTimezone"])
		}
		if dbPaths := scanner["opencodeDbPaths"].([]any); len(dbPaths) != 1 || dbPaths[0] != "/x" {
			t.Errorf("opencodeDbPaths = %#v", dbPaths)
		}
	})

	t.Run("refuses to shadow corrupt legacy file", func(t *testing.T) {
		home := t.TempDir()
		legacyPath := filepath.Join(home, "Library", "Application Support", "tokscale", "settings.json")
		if err := os.MkdirAll(filepath.Dir(legacyPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(legacyPath, []byte("{corrupt"), 0o644); err != nil {
			t.Fatal(err)
		}

		changed, primaryPath, err := EnsureShanghaiTimezone(Options{
			GOOS:    "darwin",
			HomeDir: home,
			Env:     func(string) string { return "" },
		})
		if err == nil {
			t.Fatalf("expected error for corrupt legacy file")
		}
		if changed {
			t.Fatalf("expected changed=false")
		}
		if _, statErr := os.Stat(primaryPath); !os.IsNotExist(statErr) {
			t.Fatalf("primary file must not be created when legacy is corrupt")
		}
	})
}

func TestEnsureShanghaiTimezonePreservesSymlink(t *testing.T) {
	realDir := t.TempDir()
	cfgDir := t.TempDir()
	realPath := filepath.Join(realDir, "dotfiles-settings.json")
	if err := os.WriteFile(realPath, []byte(`{"colorPalette":"teal","scanner":{"bucketTimezone":"Asia/Tokyo"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(cfgDir, "settings.json")
	if err := os.Symlink(realPath, linkPath); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable on Windows without privilege: %v", err)
		}
		t.Fatalf("create symlink: %v", err)
	}

	changed, _, err := EnsureShanghaiTimezone(Options{ConfigDir: cfgDir})
	if err != nil {
		t.Fatalf("EnsureShanghaiTimezone through symlink failed: %v", err)
	}
	if !changed {
		t.Fatalf("expected changed=true")
	}

	info, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected %s to remain a symlink", linkPath)
	}

	raw, err := os.ReadFile(realPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["colorPalette"] != "teal" {
		t.Errorf("colorPalette = %v", doc["colorPalette"])
	}
	scanner := doc["scanner"].(map[string]any)
	if scanner["bucketTimezone"] != "Asia/Shanghai" {
		t.Errorf("bucketTimezone = %v", scanner["bucketTimezone"])
	}
}
