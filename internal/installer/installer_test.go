package installer

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/FlintyLemming/ai-usage-agent/internal/config"
	"github.com/FlintyLemming/ai-usage-agent/internal/state"
)

func decodeUTF16LE(t *testing.T, raw []byte) string {
	t.Helper()
	if len(raw) < 2 || raw[0] != 0xFF || raw[1] != 0xFE {
		t.Fatalf("expected UTF-16LE BOM")
	}
	raw = raw[2:]
	units := make([]uint16, len(raw)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(raw[i*2:])
	}
	return string(utf16.Decode(units))
}

func TestEnrollAndInstallLinuxWithSpacesAndActivate(t *testing.T) {
	t.Setenv("TOKSCALE_CONFIG_DIR", "")
	var seenReq EnrollRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/enroll" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&seenReq)
		_ = json.NewEncoder(w).Encode(EnrollResponse{
			InsightURL:  "https://insight.example.com",
			AuthToken:   config.StringPtr("push-secret"),
			SourceID:    "enrolled-host",
			SourceLabel: config.StringPtr("Default Label"),
			ManifestURL: "https://insight.example.com/api/agent/manifest.json",
			AutoUpdate:  config.BoolPtr(true),
		})
	}))
	defer srv.Close()

	base := filepath.Join(t.TempDir(), "path with spaces")
	home := filepath.Join(base, "home")
	cfgPath := filepath.Join(base, "cfg", "ai-usage-reporter", "config.json")
	stateDir := filepath.Join(base, "state", "ai-usage-reporter")
	dataDir := filepath.Join(base, "data", "ai-usage-reporter")

	// Create managed current symlink so stable path is used.
	verDir := filepath.Join(dataDir, "versions", "agent-1.0.0")
	_ = os.MkdirAll(verDir, 0o755)
	_ = os.WriteFile(filepath.Join(verDir, "ai-usage-reporter"), []byte("#!/bin/sh\n"), 0o755)
	_ = os.Symlink("versions/agent-1.0.0", filepath.Join(dataDir, "current"))

	var cmds [][]string
	res, err := Install(context.Background(), InstallOptions{
		ConfigPath:     cfgPath,
		StateDir:       stateDir,
		DataDir:        dataDir,
		HomeDir:        home,
		Platform:       "linux",
		Arch:           "amd64",
		Hostname:       "devbox",
		EnrollToken:    "tok-123",
		ServerURL:      srv.URL,
		SourceID:       "override-id",
		SourceLabel:    "Custom Label",
		HasSourceLabel: true,
		Activate:       true,
		HTTPClient:     srv.Client(),
		RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if !res.Enrolled || !res.Activated {
		t.Fatalf("expected enrolled and activated: %+v", res)
	}
	if seenReq.Token != "tok-123" || seenReq.Hostname != "devbox" || seenReq.Platform != "linux-amd64" {
		t.Errorf("unexpected enroll request: %+v", seenReq)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load written config: %v", err)
	}
	if cfg.SourceID != "override-id" || cfg.SourceLabel == nil || *cfg.SourceLabel != "Custom Label" ||
		cfg.AuthToken == nil || *cfg.AuthToken != "push-secret" {
		t.Errorf("unexpected config: %+v", cfg)
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(cfgPath)
		if info.Mode().Perm() != 0o600 {
			t.Errorf("expected 0600 config perms, got %o", info.Mode().Perm())
		}
	}

	svcBytes, err := os.ReadFile(res.ServicePath)
	if err != nil {
		t.Fatal(err)
	}
	svc := string(svcBytes)
	expectedBin := filepath.Join(dataDir, "current", "ai-usage-reporter")
	if !strings.Contains(svc, `"`+expectedBin+`"`) || !strings.Contains(svc, `"`+cfgPath+`"`) {
		t.Errorf("expected quoted paths with spaces in systemd service:\n%s", svc)
	}
	if strings.Contains(svc, "TZ=") {
		t.Errorf("must not override TZ")
	}

	if len(cmds) != 2 || cmds[0][0] != "systemctl" || cmds[0][2] != "daemon-reload" || cmds[1][2] != "enable" {
		t.Errorf("unexpected activation commands: %v", cmds)
	}

	st := state.Read(stateDir)
	if st.UnitSchemaVersion != UnitSchemaVersion {
		t.Errorf("UnitSchemaVersion = %d", st.UnitSchemaVersion)
	}

	// Uninstall with --purge
	cmds = nil
	if err := Uninstall(context.Background(), UninstallOptions{
		ConfigPath: cfgPath,
		StateDir:   stateDir,
		DataDir:    dataDir,
		HomeDir:    home,
		Platform:   "linux",
		Purge:      true,
		RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			return nil, nil
		},
	}); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if _, err := os.Stat(res.ServicePath); !os.IsNotExist(err) {
		t.Errorf("expected service removed")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Errorf("expected config purged")
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Errorf("expected dataDir purged")
	}
}

func TestInstallDarwinPlistAndActivate(t *testing.T) {
	t.Setenv("TOKSCALE_CONFIG_DIR", "")
	base := t.TempDir()
	home := filepath.Join(base, "home")
	cfgPath := filepath.Join(base, "cfg", "config.json")
	stateDir := filepath.Join(base, "state")
	dataDir := filepath.Join(base, "data")

	var cmds [][]string
	res, err := Install(context.Background(), InstallOptions{
		ConfigPath: cfgPath,
		StateDir:   stateDir,
		DataDir:    dataDir,
		HomeDir:    home,
		Platform:   "darwin",
		Hostname:   "macbook",
		BinaryPath: "/usr/local/bin/ai-usage-reporter",
		Activate:   true,
		UID:        "501",
		RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("Install darwin: %v", err)
	}
	plist, err := os.ReadFile(res.PlistPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(plist)
	if !strings.Contains(text, "ai.usage-reporter.agent") || !strings.Contains(text, "<integer>300</integer>") || !strings.Contains(text, cfgPath) {
		t.Errorf("unexpected plist:\n%s", text)
	}
	if len(cmds) != 2 || cmds[0][1] != "bootout" || cmds[1][1] != "bootstrap" {
		t.Errorf("unexpected launchctl calls: %v", cmds)
	}
}

func TestInstallWindowsTaskBatVbsAndUTF16XML(t *testing.T) {
	t.Setenv("TOKSCALE_CONFIG_DIR", "")
	base := t.TempDir()
	cfgPath := filepath.Join(base, "cfg", "config.json")
	stateDir := filepath.Join(base, "state")
	dataDir := filepath.Join(base, "data")

	var cmds [][]string
	res, err := Install(context.Background(), InstallOptions{
		ConfigPath: cfgPath,
		StateDir:   stateDir,
		DataDir:    dataDir,
		HomeDir:    base,
		Platform:   "windows",
		Hostname:   "winbox",
		BinaryPath: `C:\Users\Alice\AppData\Local\ai-usage-reporter\ai-usage-reporter.exe`,
		Activate:   true,
		RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("Install windows: %v", err)
	}

	bat, _ := os.ReadFile(res.TaskBatPath)
	if !bytes.Contains(bat, []byte("current.txt")) || !bytes.Contains(bat, []byte("\r\n")) || !bytes.Contains(bat, []byte(cfgPath)) {
		t.Errorf("unexpected bat:\n%s", bat)
	}
	vbs, _ := os.ReadFile(res.TaskVBSPath)
	if !strings.Contains(string(vbs), "WScript.Shell") || !strings.Contains(string(vbs), "run-reporter.bat") {
		t.Errorf("unexpected vbs:\n%s", vbs)
	}
	xmlRaw, _ := os.ReadFile(res.TaskXMLPath)
	xmlText := decodeUTF16LE(t, xmlRaw)
	if !strings.Contains(xmlText, "wscript.exe") || !strings.Contains(xmlText, "PT5M") || !strings.Contains(xmlText, "run-reporter.vbs") {
		t.Errorf("unexpected xml:\n%s", xmlText)
	}
	if len(cmds) != 1 || cmds[0][0] != "schtasks.exe" || cmds[0][1] != "/Create" {
		t.Errorf("unexpected schtasks call: %v", cmds)
	}
}

func TestPlainInstallPreservesExistingConfig(t *testing.T) {
	t.Setenv("TOKSCALE_CONFIG_DIR", "")
	base := t.TempDir()
	cfgPath := filepath.Join(base, "config.json")
	_ = os.WriteFile(cfgPath, []byte(`{"source_id":"keep-me","insight_url":"http://x"}`), 0o600)

	_, err := Install(context.Background(), InstallOptions{
		ConfigPath: cfgPath,
		StateDir:   filepath.Join(base, "state"),
		DataDir:    filepath.Join(base, "data"),
		HomeDir:    base,
		Platform:   "linux",
		Hostname:   "host",
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := config.Load(cfgPath)
	if cfg.SourceID != "keep-me" {
		t.Errorf("expected existing config untouched, got %q", cfg.SourceID)
	}
}

func TestInstallLocksTokscaleTimezone(t *testing.T) {
	cases := []struct {
		platform     string
		settingsRel  []string
	}{
		{"linux", []string{".config", "tokscale", "settings.json"}},
		{"darwin", []string{".config", "tokscale", "settings.json"}},
		{"windows", []string{"AppData", "Roaming", "tokscale", "settings.json"}},
	}

	for _, tc := range cases {
		t.Run(tc.platform, func(t *testing.T) {
			t.Setenv("TOKSCALE_CONFIG_DIR", "")
			base := t.TempDir()
			home := filepath.Join(base, "home")
			settingsPath := filepath.Join(append([]string{home}, tc.settingsRel...)...)
			if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(settingsPath, []byte(`{"colorPalette":"purple","scanner":{"bucketTimezone":"Asia/Tokyo"}}`), 0o644); err != nil {
				t.Fatal(err)
			}

			_, err := Install(context.Background(), InstallOptions{
				ConfigPath: filepath.Join(base, "cfg", "config.json"),
				StateDir:   filepath.Join(base, "state"),
				DataDir:    filepath.Join(base, "data"),
				HomeDir:    home,
				Platform:   tc.platform,
				Hostname:   "devbox",
				BinaryPath: "/usr/local/bin/ai-usage-reporter",
			})
			if err != nil {
				t.Fatalf("Install(%s) failed: %v", tc.platform, err)
			}

			raw, err := os.ReadFile(settingsPath)
			if err != nil {
				t.Fatalf("read settings.json: %v", err)
			}
			var doc map[string]any
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatalf("unmarshal settings.json: %v", err)
			}
			if doc["colorPalette"] != "purple" {
				t.Errorf("colorPalette = %v, want purple", doc["colorPalette"])
			}
			scanner, ok := doc["scanner"].(map[string]any)
			if !ok {
				t.Fatalf("scanner not object: %#v", doc["scanner"])
			}
			if scanner["bucketTimezone"] != "Asia/Shanghai" {
				t.Errorf("bucketTimezone = %v, want Asia/Shanghai", scanner["bucketTimezone"])
			}
		})
	}
}

func TestInstallFailsOnCorruptTokscaleSettings(t *testing.T) {
	t.Setenv("TOKSCALE_CONFIG_DIR", "")
	base := t.TempDir()
	home := filepath.Join(base, "home")
	settingsPath := filepath.Join(home, ".config", "tokscale", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := Install(context.Background(), InstallOptions{
		ConfigPath: filepath.Join(base, "cfg", "config.json"),
		StateDir:   filepath.Join(base, "state"),
		DataDir:    filepath.Join(base, "data"),
		HomeDir:    home,
		Platform:   "linux",
		Hostname:   "devbox",
		BinaryPath: "/usr/local/bin/ai-usage-reporter",
	})
	if err == nil {
		t.Fatalf("expected error on corrupt tokscale settings.json")
	}

	after, readErr := os.ReadFile(settingsPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(after) != "{corrupt" {
		t.Fatalf("corrupt settings.json must remain untouched, got %q", string(after))
	}
}
