package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FlintyLemming/ai-usage-agent/internal/paths"
	"github.com/FlintyLemming/ai-usage-agent/internal/state"
)

func buildTarGz(t *testing.T, files map[string][]byte) ([]byte, string, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o755,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	data := buf.Bytes()
	h256 := sha256.Sum256(data)
	h512 := sha512.Sum512(data)
	return data, hex.EncodeToString(h256[:]), hex.EncodeToString(h512[:])
}

func buildZip(t *testing.T, files map[string][]byte) ([]byte, string, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	_ = zw.Close()
	data := buf.Bytes()
	h256 := sha256.Sum256(data)
	h512 := sha512.Sum512(data)
	return data, hex.EncodeToString(h256[:]), hex.EncodeToString(h512[:])
}

func TestUpdateUnixAgentAndTokscaleWithSidecarDylib(t *testing.T) {
	agentScript := []byte("#!/bin/sh\necho 'ai-usage-reporter 1.1.0 (darwin-arm64)'\n")
	agentTar, agentSHA256, _ := buildTarGz(t, map[string][]byte{
		"ai-usage-reporter": agentScript,
	})
	tokScript := []byte("#!/bin/sh\necho 'tokscale 0.5.0'\n")
	dylibBytes := []byte("fake-macho-dylib-content")
	tokTar, _, tokSHA512 := buildTarGz(t, map[string][]byte{
		"package/bin/tokscale":                  tokScript,
		"package/bin/libFoundationModels.dylib": dylibBytes,
		"package/package.json":                  []byte(`{"name":"@tokscale/cli-darwin-arm64"}`),
	})

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			m := Manifest{
				SchemaVersion: 1,
				Agent: &ComponentManifest{
					Version: "1.1.0",
					Assets: map[string]Asset{
						"darwin-arm64": {
							Filename: "ai-usage-reporter_1.1.0_darwin-arm64.tar.gz",
							URL:      srv.URL + "/agent.tar.gz",
							SHA256:   agentSHA256,
						},
					},
				},
				Tokscale: &ComponentManifest{
					Version: "0.5.0",
					Assets: map[string]Asset{
						"darwin-arm64": {
							Filename: "tokscale_0.5.0_darwin-arm64.tgz",
							URL:      srv.URL + "/tokscale.tgz",
							SHA512:   tokSHA512,
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(m)
		case "/agent.tar.gz":
			_, _ = w.Write(agentTar)
		case "/tokscale.tgz":
			_, _ = w.Write(tokTar)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	dataDir := t.TempDir()

	// Seed an older agent 1.0.0 + very old 0.9.0 so we test previous tracking + GC.
	for _, oldVer := range []string{"0.9.0", "1.0.0"} {
		dir := paths.AgentVersionDir(dataDir, oldVer)
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "ai-usage-reporter"), []byte("#!/bin/sh\necho old\n"), 0o755)
	}
	_ = SwitchPointer(dataDir, "darwin", "current", "current.txt", "versions/agent-1.0.0")

	res, err := Run(context.Background(), Options{
		StateDir:               stateDir,
		DataDir:                dataDir,
		ManifestURL:            srv.URL + "/manifest.json",
		CurrentAgentVersion:    "1.0.0",
		CurrentTokscaleVersion: "0.4.0",
		Platform:               "darwin-arm64",
		GOOS:                   "darwin",
		HTTPClient:             srv.Client(),
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !res.Agent.Updated || !res.Tokscale.Updated {
		t.Fatalf("expected both updated: %+v", res)
	}

	// Verify symlinks switched atomically.
	agentLink, _ := os.Readlink(filepath.Join(dataDir, "current"))
	if agentLink != "versions/agent-1.1.0" {
		t.Errorf("current symlink = %q", agentLink)
	}
	tokLink, _ := os.Readlink(filepath.Join(dataDir, "tokscale-current"))
	if tokLink != "versions/tokscale-0.5.0" {
		t.Errorf("tokscale-current symlink = %q", tokLink)
	}

	// Verify sidecar dylib preserved alongside tokscale!
	dylibPath := filepath.Join(dataDir, "tokscale-current", "bin", "libFoundationModels.dylib")
	gotDylib, err := os.ReadFile(dylibPath)
	if err != nil || !bytes.Equal(gotDylib, dylibBytes) {
		t.Fatalf("expected sidecar dylib preserved, err=%v got=%q", err, gotDylib)
	}

	// Verify rollback tracking recorded in state.json.
	st := state.Read(stateDir)
	if st.PendingVerifyVersion != "1.1.0" || st.PreviousAgentVersion != "1.0.0" {
		t.Errorf("unexpected rollback state: %+v", st)
	}

	// Verify GC pruned 0.9.0 while keeping 1.1.0 and 1.0.0.
	if _, err := os.Stat(paths.AgentVersionDir(dataDir, "0.9.0")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected 0.9.0 pruned")
	}
	if _, err := os.Stat(paths.AgentVersionDir(dataDir, "1.0.0")); err != nil {
		t.Errorf("expected N-1 (1.0.0) preserved")
	}
}

func TestUpdateWindowsZipAndPointerFiles(t *testing.T) {
	agentZip, agentSHA256, _ := buildZip(t, map[string][]byte{
		"ai-usage-reporter.exe": []byte("MZ-fake-exe"),
	})
	tokTar, tokSHA256, _ := buildTarGz(t, map[string][]byte{
		"package/bin/tokscale.exe": []byte("MZ-fake-tokscale"),
	})

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			m := Manifest{
				SchemaVersion: 1,
				Agent: &ComponentManifest{
					Version: "2.0.0",
					Assets: map[string]Asset{
						"windows-amd64": {
							Filename: "ai-usage-reporter_2.0.0_windows-amd64.zip",
							URL:      srv.URL + "/agent.zip",
							SHA256:   agentSHA256,
						},
					},
				},
				Tokscale: &ComponentManifest{
					Version: "0.6.0",
					Assets: map[string]Asset{
						"windows-amd64": {
							Filename: "tokscale_0.6.0_windows-amd64.tgz",
							URL:      srv.URL + "/tokscale.tgz",
							SHA256:   tokSHA256,
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(m)
		case "/agent.zip":
			_, _ = w.Write(agentZip)
		case "/tokscale.tgz":
			_, _ = w.Write(tokTar)
		}
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	dataDir := t.TempDir()
	res, err := Run(context.Background(), Options{
		StateDir:            stateDir,
		DataDir:             dataDir,
		ManifestURL:         srv.URL + "/manifest.json",
		CurrentAgentVersion: "1.0.0",
		Platform:            "windows-amd64",
		GOOS:                "windows",
		HTTPClient:          srv.Client(),
		SmokeTest:           func(ctx context.Context, component, binPath string) error { return nil },
	})
	if err != nil {
		t.Fatalf("Windows update failed: %v", err)
	}
	if !res.Agent.Updated || !res.Tokscale.Updated {
		t.Fatalf("expected both updated")
	}

	curTxt, err := os.ReadFile(filepath.Join(dataDir, "current.txt"))
	if err != nil || strings.TrimSpace(string(curTxt)) != `versions\agent-2.0.0` {
		t.Errorf("current.txt = %q (err=%v)", curTxt, err)
	}
	tokTxt, err := os.ReadFile(filepath.Join(dataDir, "tokscale-current.txt"))
	if err != nil || strings.TrimSpace(string(tokTxt)) != `versions\tokscale-0.6.0` {
		t.Errorf("tokscale-current.txt = %q (err=%v)", tokTxt, err)
	}
}

func TestUpdateFailsClosedWithoutChecksumOrOnMismatch(t *testing.T) {
	agentTar, _, _ := buildTarGz(t, map[string][]byte{"ai-usage-reporter": []byte("bin")})
	var manifest Manifest
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/manifest.json" {
			_ = json.NewEncoder(w).Encode(manifest)
			return
		}
		_, _ = w.Write(agentTar)
	}))
	defer srv.Close()

	// Case 1: Neither sha256 nor sha512 -> fail closed
	manifest = Manifest{
		SchemaVersion: 1,
		Agent: &ComponentManifest{
			Version: "1.2.0",
			Assets: map[string]Asset{
				"linux-amd64": {Filename: "a.tar.gz", URL: srv.URL + "/a.tar.gz"},
			},
		},
	}
	_, err := Run(context.Background(), Options{
		StateDir:            t.TempDir(),
		DataDir:             t.TempDir(),
		ManifestURL:         srv.URL + "/manifest.json",
		CurrentAgentVersion: "1.0.0",
		Platform:            "linux-amd64",
		GOOS:                "linux",
		HTTPClient:          srv.Client(),
	})
	if err == nil || !strings.Contains(err.Error(), "neither sha256 nor sha512") {
		t.Fatalf("expected fail-closed checksum error, got %v", err)
	}

	// Case 2: Wrong sha256 -> mismatch error
	manifest.Agent.Assets["linux-amd64"] = Asset{
		Filename: "a.tar.gz",
		URL:      srv.URL + "/a.tar.gz",
		SHA256:   strings.Repeat("0", 64),
	}
	_, err = Run(context.Background(), Options{
		StateDir:            t.TempDir(),
		DataDir:             t.TempDir(),
		ManifestURL:         srv.URL + "/manifest.json",
		CurrentAgentVersion: "1.0.0",
		Platform:            "linux-amd64",
		GOOS:                "linux",
		HTTPClient:          srv.Client(),
	})
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}
}

func TestRollbackAfterThreeConsecutiveFailures(t *testing.T) {
	stateDir := t.TempDir()
	dataDir := t.TempDir()
	for _, v := range []string{"1.0.0", "1.1.0"} {
		dir := paths.AgentVersionDir(dataDir, v)
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "ai-usage-reporter"), []byte("#!/bin/sh\n"), 0o755)
	}
	_ = SwitchPointer(dataDir, "linux", "current", "current.txt", "versions/agent-1.1.0")
	_, _ = state.Update(stateDir, func(s *state.State) {
		s.PreviousAgentVersion = "1.0.0"
		s.PendingVerifyVersion = "1.1.0"
	})

	now := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
	for i := 1; i <= 2; i++ {
		rb, err := RecordRunFailureAndMaybeRollback(stateDir, dataDir, "linux", "1.1.0", now)
		if err != nil || rb != "" {
			t.Fatalf("failure %d should not roll back yet: rb=%q err=%v", i, rb, err)
		}
	}
	// 3rd failure triggers rollback!
	rb, err := RecordRunFailureAndMaybeRollback(stateDir, dataDir, "linux", "1.1.0", now)
	if err != nil || rb != "1.0.0" {
		t.Fatalf("expected rollback to 1.0.0, got rb=%q err=%v", rb, err)
	}
	link, _ := os.Readlink(filepath.Join(dataDir, "current"))
	if link != "versions/agent-1.0.0" {
		t.Errorf("pointer after rollback = %q", link)
	}
	st := state.Read(stateDir)
	if st.PendingVerifyVersion != "" || ShouldAttemptAutoUpdate(st, now.Add(time.Minute)) {
		t.Errorf("expected pending_verify cleared and backoff active: %+v", st)
	}
}

func TestRecordRunSuccessClearsPendingVerify(t *testing.T) {
	stateDir := t.TempDir()
	_, _ = state.Update(stateDir, func(s *state.State) {
		s.PendingVerifyVersion = "1.1.0"
		s.PendingVerifyFailures = 2
	})
	RecordRunSuccess(stateDir, "v1.1.0")
	st := state.Read(stateDir)
	if st.PendingVerifyVersion != "" || st.PendingVerifyFailures != 0 {
		t.Errorf("expected pending verify cleared, got %+v", st)
	}
}

func TestPreviousAgentVersionCapturedBeforeSymlinkFlipWhenRunningDev(t *testing.T) {
	agentScript := []byte("#!/bin/sh\necho 'ai-usage-reporter 1.1.0 (linux-amd64)'\n")
	agentTar, agentSHA256, _ := buildTarGz(t, map[string][]byte{
		"ai-usage-reporter": agentScript,
	})

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			_ = json.NewEncoder(w).Encode(Manifest{
				SchemaVersion: 1,
				Agent: &ComponentManifest{
					Version: "1.1.0",
					Assets: map[string]Asset{
						"linux-amd64": {
							Filename: "ai-usage-reporter_1.1.0_linux-amd64.tar.gz",
							URL:      srv.URL + "/agent.tar.gz",
							SHA256:   agentSHA256,
						},
					},
				},
			})
		case "/agent.tar.gz":
			_, _ = w.Write(agentTar)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	dataDir := t.TempDir()
	oldDir := paths.AgentVersionDir(dataDir, "1.0.0")
	_ = os.MkdirAll(oldDir, 0o755)
	_ = os.WriteFile(filepath.Join(oldDir, "ai-usage-reporter"), []byte("#!/bin/sh\necho old\n"), 0o755)
	_ = SwitchPointer(dataDir, "linux", "current", "current.txt", "versions/agent-1.0.0")

	res, err := Run(context.Background(), Options{
		StateDir:            stateDir,
		DataDir:             dataDir,
		ManifestURL:         srv.URL + "/manifest.json",
		CurrentAgentVersion: "dev",
		Platform:            "linux-amd64",
		GOOS:                "linux",
		HTTPClient:          srv.Client(),
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !res.Agent.Updated {
		t.Fatalf("expected agent updated")
	}
	st := state.Read(stateDir)
	if st.PreviousAgentVersion != "1.0.0" {
		t.Fatalf("expected PreviousAgentVersion=1.0.0 captured before symlink flip, got %q", st.PreviousAgentVersion)
	}
	if st.PendingVerifyVersion != "1.1.0" {
		t.Fatalf("expected PendingVerifyVersion=1.1.0, got %q", st.PendingVerifyVersion)
	}
}
