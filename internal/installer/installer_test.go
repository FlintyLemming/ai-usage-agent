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
		ConfigPath:  cfgPath,
		StateDir:    stateDir,
		DataDir:     dataDir,
		HomeDir:     home,
		Platform:    "linux",
		Arch:        "amd64",
		Hostname:    "devbox",
		EnrollToken: "tok-123",
		ServerURL:   srv.URL,
		SourceID:    "override-id",
		Activate:    true,
		HTTPClient:  srv.Client(),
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
	if seenReq.Token != "tok-123" || seenReq.Hostname != "devbox" || seenReq.Platform != "linux-amd64" || seenReq.SourceID != "override-id" {
		t.Errorf("unexpected enroll request: %+v", seenReq)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load written config: %v", err)
	}
	if cfg.SourceID != "override-id" || cfg.AuthToken == nil || *cfg.AuthToken != "push-secret" {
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

func TestEnrollmentWithExistingConfig(t *testing.T) {
	t.Setenv("TOKSCALE_CONFIG_DIR", "")
	root := t.TempDir()
	cfgPath := filepath.Join(root, "config.json")
	dataDir := filepath.Join(root, "custom-data")
	oldConfig, err := json.Marshal(config.Config{
		SourceID:              "existing-id",
		InsightURL:            "https://insight.example.com",
		DataDir:               dataDir,
		TokscaleBin:           "custom-tokscale",
		TokscaleArgs:          []string{"graph"},
		LookbackDays:          29,
		RequestTimeoutSeconds: 41,
		AutoUpdate:            config.BoolPtr(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, oldConfig, 0o600); err != nil {
		t.Fatal(err)
	}
	requests := make(chan EnrollRequest, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var enrollment EnrollRequest
		if err := json.NewDecoder(r.Body).Decode(&enrollment); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		requests <- enrollment
		_ = json.NewEncoder(w).Encode(EnrollResponse{
			SourceID:   "token-default-id",
			AuthToken:  config.StringPtr("renewed-token"),
			AutoUpdate: config.BoolPtr(true),
		})
	}))
	defer srv.Close()
	opts := InstallOptions{
		ConfigPath:  cfgPath,
		StateDir:    filepath.Join(root, "state"),
		HomeDir:     root,
		Platform:    "linux",
		EnrollToken: "tok-123",
		ServerURL:   srv.URL,
		HTTPClient:  srv.Client(),
	}

	if _, err := Install(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "agent config already exists") {
		t.Fatalf("expected existing config error, got %v", err)
	}
	if len(requests) != 0 {
		t.Fatal("repeated install submitted an enrollment request")
	}
	if raw, err := os.ReadFile(cfgPath); err != nil || !bytes.Equal(raw, oldConfig) {
		t.Fatalf("repeated install altered the existing config, read error %v", err)
	}

	opts.ReEnroll = true
	for _, changeID := range []string{"", "explicit-new-id"} {
		opts.SourceID = changeID
		expectedID := changeID
		if expectedID == "" {
			expectedID = "existing-id"
		}
		if _, err := Install(context.Background(), opts); err != nil {
			t.Fatalf("explicit re-enrollment failed: %v", err)
		}
		select {
		case got := <-requests:
			if got.SourceID != expectedID {
				t.Errorf("requested source ID = %q, want %q", got.SourceID, expectedID)
			}
		default:
			t.Fatal("re-enrollment did not submit a request")
		}
		cfg, err := config.Load(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.SourceID != expectedID || cfg.AuthToken == nil || *cfg.AuthToken != "renewed-token" {
			t.Error("re-enrollment did not retain the requested identity with the renewed credentials")
		}
		if cfg.DataDir != dataDir || cfg.TokscaleBin != "custom-tokscale" || !cfg.HasTokscaleArgs ||
			len(cfg.TokscaleArgs) != 1 || cfg.TokscaleArgs[0] != "graph" || cfg.LookbackDays != 29 ||
			cfg.RequestTimeoutSeconds != 41 || cfg.AutoUpdateEnabled() {
			t.Error("re-enrollment replaced local settings")
		}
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
		platform    string
		settingsRel []string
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
