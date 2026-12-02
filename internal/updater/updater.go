package updater

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/FlintyLemming/ai-usage-agent/internal/config"
	"github.com/FlintyLemming/ai-usage-agent/internal/paths"
	"github.com/FlintyLemming/ai-usage-agent/internal/state"
	"github.com/FlintyLemming/ai-usage-agent/internal/version"
)

const (
	MaxDownloadBytes          = 256 << 20 // 256 MiB
	RollbackFailureThreshold  = 3
	DefaultDownloadTimeout    = 120 * time.Second
	DefaultManifestTimeout    = 30 * time.Second
	DefaultSmokeTestTimeout   = 15 * time.Second
	MaxUpdateBackoff          = 6 * time.Hour
	InitialUpdateBackoff      = 15 * time.Minute
)

// Manifest matches GET /api/agent/manifest.json.
type Manifest struct {
	SchemaVersion int                `json:"schema_version"`
	GeneratedAt   string             `json:"generated_at,omitempty"`
	Agent         *ComponentManifest `json:"agent,omitempty"`
	Tokscale      *ComponentManifest `json:"tokscale,omitempty"`
}

// ComponentManifest describes one updatable component (agent or tokscale).
type ComponentManifest struct {
	Version string           `json:"version"`
	Assets  map[string]Asset `json:"assets"`
}

// Asset describes a platform-specific archive with cryptographic checksums.
type Asset struct {
	Filename string `json:"filename"`
	URL      string `json:"url"`
	SHA256   string `json:"sha256,omitempty"`
	SHA512   string `json:"sha512,omitempty"`
}

// Options configures an Update run.
type Options struct {
	Config                 *config.Config
	StateDir               string
	DataDir                string
	ManifestURL            string
	CheckOnly              bool
	Force                  bool
	AgentOnly              bool
	TokscaleOnly           bool
	CurrentAgentVersion    string
	CurrentTokscaleVersion string
	Platform               string
	GOOS                   string
	HTTPClient             *http.Client
	SmokeTest              func(ctx context.Context, component, binPath string) error
	Now                    func() time.Time
}

// ComponentResult summarizes what happened for a single component.
type ComponentResult struct {
	CurrentVersion string
	TargetVersion  string
	UpdateNeeded   bool
	Updated        bool
	SkippedReason  string
	BinaryPath     string
}

// Result summarizes the outcome of an update check or execution.
type Result struct {
	ManifestURL string
	Platform    string
	Agent       ComponentResult
	Tokscale    ComponentResult
	Locked      bool
}

// ValidateVersion ensures a version string is non-empty and safe for use as a directory component.
func ValidateVersion(v string) (string, error) {
	norm := version.Normalize(v)
	if norm == "" {
		return "", errors.New("empty version")
	}
	if strings.ContainsAny(norm, "/\\\x00") || strings.Contains(norm, "..") {
		return "", fmt.Errorf("unsafe version string: %q", v)
	}
	return norm, nil
}

// ShouldAttemptAutoUpdate checks whether backoff allows an automatic update attempt.
func ShouldAttemptAutoUpdate(st state.State, now time.Time) bool {
	if st.NextUpdateAllowedAt == "" {
		return true
	}
	allowedAt, err := time.Parse(time.RFC3339, st.NextUpdateAllowedAt)
	if err != nil {
		return true
	}
	return !now.Before(allowedAt)
}

// BackoffDuration calculates exponential backoff for failed auto-update attempts.
func BackoffDuration(consecutiveFailures int) time.Duration {
	if consecutiveFailures <= 0 {
		return 0
	}
	d := InitialUpdateBackoff
	for i := 1; i < consecutiveFailures; i++ {
		d *= 2
		if d >= MaxUpdateBackoff {
			return MaxUpdateBackoff
		}
	}
	return d
}

// RecordUpdateSuccess resets update backoff counters in state.json.
func RecordUpdateSuccess(stateDir string, now time.Time) {
	if now.IsZero() {
		now = time.Now()
	}
	_, _ = state.Update(stateDir, func(s *state.State) {
		s.LastUpdateAttemptAt = now.Format(time.RFC3339)
		s.LastUpdateError = ""
		s.UpdateConsecutiveFailures = 0
		s.NextUpdateAllowedAt = ""
	})
}

// RecordUpdateFailure increments update failure backoff in state.json.
func RecordUpdateFailure(stateDir string, err error, now time.Time) {
	if now.IsZero() {
		now = time.Now()
	}
	_, _ = state.Update(stateDir, func(s *state.State) {
		s.LastUpdateAttemptAt = now.Format(time.RFC3339)
		if err != nil {
			s.LastUpdateError = err.Error()
		}
		s.UpdateConsecutiveFailures++
		backoff := BackoffDuration(s.UpdateConsecutiveFailures)
		s.NextUpdateAllowedAt = now.Add(backoff).Format(time.RFC3339)
	})
}

// RecordRunSuccess clears pending_verify_version once the newly updated binary succeeds.
func RecordRunSuccess(stateDir, runningVer string) {
	norm := version.Normalize(runningVer)
	if norm == "" {
		return
	}
	st := state.Read(stateDir)
	if st.PendingVerifyVersion != "" && version.Normalize(st.PendingVerifyVersion) == norm {
		_, _ = state.Update(stateDir, func(s *state.State) {
			s.PendingVerifyVersion = ""
			s.PendingVerifyFailures = 0
		})
	}
}

// RecordRunFailureAndMaybeRollback tracks consecutive failures of a newly updated
// agent binary before its first success, rolling back to previous_agent_version
// once RollbackFailureThreshold (3) is reached.
func RecordRunFailureAndMaybeRollback(stateDir, dataDir, goos, runningVer string, now time.Time) (string, error) {
	if goos == "" {
		goos = runtime.GOOS
	}
	if now.IsZero() {
		now = time.Now()
	}
	norm := version.Normalize(runningVer)
	if norm == "" {
		return "", nil
	}
	st := state.Read(stateDir)
	if st.PendingVerifyVersion == "" || version.Normalize(st.PendingVerifyVersion) != norm {
		return "", nil
	}
	newFailures := st.PendingVerifyFailures + 1
	if newFailures < RollbackFailureThreshold {
		_, err := state.Update(stateDir, func(s *state.State) {
			s.PendingVerifyFailures = newFailures
		})
		return "", err
	}

	prev := version.Normalize(st.PreviousAgentVersion)
	if prev == "" {
		_, err := state.Update(stateDir, func(s *state.State) {
			s.PendingVerifyFailures = newFailures
		})
		return "", err
	}

	prevBin := filepath.Join(paths.AgentVersionDir(dataDir, prev), paths.AgentBinaryName(goos))
	if info, err := os.Stat(prevBin); err != nil || info.IsDir() {
		_, _ = state.Update(stateDir, func(s *state.State) {
			s.PendingVerifyFailures = newFailures
		})
		return "", fmt.Errorf("rollback target missing: %s", prevBin)
	}

	if err := SwitchPointer(dataDir, goos, "current", "current.txt", "versions/agent-"+prev); err != nil {
		return "", fmt.Errorf("rollback pointer switch failed: %w", err)
	}

	_, err := state.Update(stateDir, func(s *state.State) {
		s.PendingVerifyVersion = ""
		s.PendingVerifyFailures = 0
		s.LastUpdateError = fmt.Sprintf("rolled back from %s to %s after %d consecutive failures", norm, prev, newFailures)
		s.UpdateConsecutiveFailures++
		s.NextUpdateAllowedAt = now.Add(BackoffDuration(s.UpdateConsecutiveFailures)).Format(time.RFC3339)
	})
	return prev, err
}

// Run fetches the manifest, checks versions, and updates agent and/or tokscale.
func Run(ctx context.Context, opts Options) (*Result, error) {
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.Platform == "" {
		opts.Platform = version.Platform()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.CurrentAgentVersion == "" {
		opts.CurrentAgentVersion = version.Version
	}
	if opts.DataDir == "" {
		if opts.Config != nil {
			opts.DataDir = opts.Config.ResolvedDataDir()
		} else {
			opts.DataDir = paths.DataDir("")
		}
	}
	if opts.StateDir == "" {
		opts.StateDir = paths.StateDir()
	}
	if opts.CurrentTokscaleVersion == "" {
		if _, v, ok := paths.ResolveCurrentTokscale(opts.DataDir, opts.GOOS); ok {
			opts.CurrentTokscaleVersion = v
		}
	}

	manifestURL := strings.TrimSpace(opts.ManifestURL)
	if manifestURL == "" && opts.Config != nil {
		manifestURL = opts.Config.ResolvedManifestURL()
	}
	if manifestURL == "" {
		return nil, errors.New("manifest URL is required (provide --manifest-url or configure insight_url)")
	}

	res := &Result{
		ManifestURL: manifestURL,
		Platform:    opts.Platform,
		Agent:       ComponentResult{CurrentVersion: version.Normalize(opts.CurrentAgentVersion)},
		Tokscale:    ComponentResult{CurrentVersion: version.Normalize(opts.CurrentTokscaleVersion)},
	}

	if !opts.CheckOnly {
		lock, err := state.AcquireUpdateLock(opts.StateDir)
		if err != nil {
			if errors.Is(err, state.ErrUpdateLocked) {
				res.Locked = true
				return res, state.ErrUpdateLocked
			}
			return res, err
		}
		defer func() { _ = lock.Release() }()
	}

	manifest, err := FetchManifest(ctx, manifestURL, opts.HTTPClient)
	if err != nil {
		return res, err
	}

	doAgent := !opts.TokscaleOnly
	doTokscale := !opts.AgentOnly

	// Evaluate Tokscale first or Agent first — updating Tokscale first ensures
	// the new binary already has the matching tokscale ready if agent switches.
	if doTokscale && manifest.Tokscale != nil && strings.TrimSpace(manifest.Tokscale.Version) != "" {
		targetVer, err := ValidateVersion(manifest.Tokscale.Version)
		if err != nil {
			return res, fmt.Errorf("invalid tokscale version in manifest: %w", err)
		}
		res.Tokscale.TargetVersion = targetVer
		needed := opts.Force || targetVer != res.Tokscale.CurrentVersion
		res.Tokscale.UpdateNeeded = needed
		if !opts.CheckOnly && needed {
			asset, ok := manifest.Tokscale.Assets[opts.Platform]
			if !ok {
				return res, fmt.Errorf("manifest has no tokscale asset for platform %s", opts.Platform)
			}
			binPath, err := updateTokscale(ctx, opts, targetVer, asset)
			if err != nil {
				return res, fmt.Errorf("tokscale update failed: %w", err)
			}
			res.Tokscale.Updated = true
			res.Tokscale.BinaryPath = binPath
			_ = PruneVersions(opts.DataDir, "tokscale-", targetVer, res.Tokscale.CurrentVersion)
		}
	}

	if doAgent && manifest.Agent != nil && strings.TrimSpace(manifest.Agent.Version) != "" {
		targetVer, err := ValidateVersion(manifest.Agent.Version)
		if err != nil {
			return res, fmt.Errorf("invalid agent version in manifest: %w", err)
		}
		res.Agent.TargetVersion = targetVer
		needed := opts.Force || targetVer != res.Agent.CurrentVersion
		res.Agent.UpdateNeeded = needed
		if !opts.CheckOnly && needed {
			asset, ok := manifest.Agent.Assets[opts.Platform]
			if !ok {
				return res, fmt.Errorf("manifest has no agent asset for platform %s", opts.Platform)
			}
			// Capture previous version before updateAgent() flips the current pointer.
			prevVer := determinePreviousAgentVersion(opts.DataDir, opts.GOOS, res.Agent.CurrentVersion, targetVer)
			binPath, err := updateAgent(ctx, opts, targetVer, asset)
			if err != nil {
				return res, fmt.Errorf("agent update failed: %w", err)
			}
			res.Agent.Updated = true
			res.Agent.BinaryPath = binPath

			_, _ = state.Update(opts.StateDir, func(s *state.State) {
				if prevVer != "" {
					s.PreviousAgentVersion = prevVer
				}
				s.PendingVerifyVersion = targetVer
				s.PendingVerifyFailures = 0
			})
			_ = PruneVersions(opts.DataDir, "agent-", targetVer, prevVer)
		}
	}

	return res, nil
}

func determinePreviousAgentVersion(dataDir, goos, currentVer, targetVer string) string {
	// Prefer currently installed version directory if it differs from targetVer.
	if currentVer != "" && currentVer != "dev" && currentVer != targetVer {
		if info, err := os.Stat(filepath.Join(paths.AgentVersionDir(dataDir, currentVer), paths.AgentBinaryName(goos))); err == nil && !info.IsDir() {
			return currentVer
		}
	}
	if _, ver, ok := paths.ResolveCurrentAgent(dataDir, goos); ok {
		norm := version.Normalize(ver)
		if norm != "" && norm != targetVer {
			return norm
		}
	}
	return ""
}

// FetchManifest downloads and parses manifest.json.
func FetchManifest(ctx context.Context, manifestURL string, client *http.Client) (*Manifest, error) {
	if client == nil {
		client = &http.Client{Timeout: DefaultManifestTimeout}
	}
	reqCtx, cancel := context.WithTimeout(ctx, DefaultManifestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build manifest request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", version.UserAgent())

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("fetch manifest: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("parse manifest JSON: %w", err)
	}
	if m.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported manifest schema_version: %d", m.SchemaVersion)
	}
	return &m, nil
}

func updateAgent(ctx context.Context, opts Options, targetVer string, asset Asset) (string, error) {
	archivePath, err := downloadAndVerify(ctx, opts, "agent", targetVer, asset)
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(archivePath) }()

	versionsDir := paths.VersionsDir(opts.DataDir)
	if err := os.MkdirAll(versionsDir, 0o755); err != nil {
		return "", err
	}
	tmpDir := filepath.Join(versionsDir, fmt.Sprintf("agent-%s.tmp-%s", targetVer, randomHex(4)))
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return "", err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	binName := paths.AgentBinaryName(opts.GOOS)
	if strings.HasSuffix(strings.ToLower(asset.Filename), ".zip") || strings.HasSuffix(strings.ToLower(asset.URL), ".zip") {
		if err := extractAgentZip(archivePath, tmpDir, binName); err != nil {
			return "", err
		}
	} else {
		if err := extractAgentTarGz(archivePath, tmpDir, binName); err != nil {
			return "", err
		}
	}

	tmpBin := filepath.Join(tmpDir, binName)
	if opts.GOOS != "windows" {
		if err := os.Chmod(tmpBin, 0o755); err != nil {
			return "", fmt.Errorf("chmod agent binary: %w", err)
		}
	}

	if err := runSmokeTest(ctx, opts, "agent", tmpBin); err != nil {
		return "", fmt.Errorf("agent smoke test failed: %w", err)
	}

	finalDir := paths.AgentVersionDir(opts.DataDir, targetVer)
	if err := replaceDir(tmpDir, finalDir); err != nil {
		return "", err
	}
	cleanupTmp = false

	if err := SwitchPointer(opts.DataDir, opts.GOOS, "current", "current.txt", "versions/agent-"+targetVer); err != nil {
		return "", err
	}
	return filepath.Join(finalDir, binName), nil
}

func updateTokscale(ctx context.Context, opts Options, targetVer string, asset Asset) (string, error) {
	archivePath, err := downloadAndVerify(ctx, opts, "tokscale", targetVer, asset)
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(archivePath) }()

	versionsDir := paths.VersionsDir(opts.DataDir)
	if err := os.MkdirAll(versionsDir, 0o755); err != nil {
		return "", err
	}
	tmpDir := filepath.Join(versionsDir, fmt.Sprintf("tokscale-%s.tmp-%s", targetVer, randomHex(4)))
	tmpBinDir := filepath.Join(tmpDir, "bin")
	if err := os.MkdirAll(tmpBinDir, 0o755); err != nil {
		return "", err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	binName := paths.TokscaleBinaryName(opts.GOOS)
	if err := extractTokscaleTarGz(archivePath, tmpBinDir, binName, opts.GOOS); err != nil {
		return "", err
	}

	tmpBin := filepath.Join(tmpBinDir, binName)
	if info, err := os.Stat(tmpBin); err != nil || info.IsDir() {
		return "", fmt.Errorf("extracted tokscale archive missing %s", binName)
	}
	if opts.GOOS != "windows" {
		if err := os.Chmod(tmpBin, 0o755); err != nil {
			return "", fmt.Errorf("chmod tokscale binary: %w", err)
		}
	}

	if err := runSmokeTest(ctx, opts, "tokscale", tmpBin); err != nil {
		return "", fmt.Errorf("tokscale smoke test failed: %w", err)
	}

	finalDir := paths.TokscaleVersionDir(opts.DataDir, targetVer)
	if err := replaceDir(tmpDir, finalDir); err != nil {
		return "", err
	}
	cleanupTmp = false

	if err := SwitchPointer(opts.DataDir, opts.GOOS, "tokscale-current", "tokscale-current.txt", "versions/tokscale-"+targetVer); err != nil {
		return "", err
	}
	return filepath.Join(finalDir, "bin", binName), nil
}

func downloadAndVerify(ctx context.Context, opts Options, component, ver string, asset Asset) (string, error) {
	wantSHA256 := strings.ToLower(strings.TrimSpace(asset.SHA256))
	wantSHA512 := strings.ToLower(strings.TrimSpace(asset.SHA512))
	if wantSHA256 == "" && wantSHA512 == "" {
		return "", fmt.Errorf("refusing to download %s %s: asset has neither sha256 nor sha512 checksum", component, ver)
	}
	if strings.TrimSpace(asset.URL) == "" {
		return "", fmt.Errorf("asset URL is empty for %s %s", component, ver)
	}

	stagingDir := paths.StagingDir(opts.DataDir)
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return "", fmt.Errorf("create staging dir: %w", err)
	}

	partPath := filepath.Join(stagingDir, fmt.Sprintf("%s-%s-%s.part", component, ver, randomHex(4)))
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(partPath)
		}
	}()

	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: DefaultDownloadTimeout}
	}
	reqCtx, cancel := context.WithTimeout(ctx, DefaultDownloadTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, asset.URL, nil)
	if err != nil {
		_ = f.Close()
		return "", err
	}
	req.Header.Set("User-Agent", version.UserAgent())

	resp, err := client.Do(req)
	if err != nil {
		_ = f.Close()
		return "", fmt.Errorf("download %s: %w", asset.URL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = f.Close()
		return "", fmt.Errorf("download %s: HTTP %d", asset.URL, resp.StatusCode)
	}

	h256 := sha256.New()
	h512 := sha512.New()
	mw := io.MultiWriter(f, h256, h512)
	written, err := io.Copy(mw, io.LimitReader(resp.Body, MaxDownloadBytes+1))
	if err != nil {
		_ = f.Close()
		return "", fmt.Errorf("stream %s: %w", asset.URL, err)
	}
	if written > MaxDownloadBytes {
		_ = f.Close()
		return "", fmt.Errorf("archive %s exceeds maximum allowed size (%d bytes)", asset.Filename, MaxDownloadBytes)
	}
	if err := f.Close(); err != nil {
		return "", err
	}

	gotSHA256 := hex.EncodeToString(h256.Sum(nil))
	gotSHA512 := hex.EncodeToString(h512.Sum(nil))

	if wantSHA256 != "" && gotSHA256 != wantSHA256 {
		return "", fmt.Errorf("sha256 mismatch for %s: got %s, want %s", asset.Filename, gotSHA256, wantSHA256)
	}
	if wantSHA512 != "" && gotSHA512 != wantSHA512 {
		return "", fmt.Errorf("sha512 mismatch for %s: got %s, want %s", asset.Filename, gotSHA512, wantSHA512)
	}

	cleanup = false
	return partPath, nil
}

func extractAgentTarGz(archivePath, destDir, binName string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open gzip: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)

	found := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if filepath.Base(hdr.Name) == binName {
			outPath := filepath.Join(destDir, binName)
			if err := writeStreamFile(outPath, tr, 0o755); err != nil {
				return err
			}
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("agent archive does not contain %s", binName)
	}
	return nil
}

func extractAgentZip(archivePath, destDir, binName string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("open zip: %w", err)
	}
	defer zr.Close()

	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() {
			continue
		}
		if strings.EqualFold(filepath.Base(zf.Name), binName) {
			rc, err := zf.Open()
			if err != nil {
				return err
			}
			err = writeStreamFile(filepath.Join(destDir, binName), rc, 0o755)
			_ = rc.Close()
			return err
		}
	}
	return fmt.Errorf("agent zip does not contain %s", binName)
}

func extractTokscaleTarGz(archivePath, destBinDir, binName, goos string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open tokscale gzip: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)

	extractedCount := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tokscale tar: %w", err)
		}

		// Clean path and look for package/bin/<rel> (or ./package/bin/<rel>).
		cleanName := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(hdr.Name)), "./")
		var rel string
		switch {
		case strings.HasPrefix(cleanName, "package/bin/"):
			rel = strings.TrimPrefix(cleanName, "package/bin/")
		case strings.HasPrefix(cleanName, "bin/"):
			rel = strings.TrimPrefix(cleanName, "bin/")
		default:
			continue
		}
		if rel == "" || rel == "." || strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") {
			continue
		}

		targetPath := filepath.Join(destBinDir, filepath.FromSlash(rel))
		if !isPathWithinDir(destBinDir, targetPath) {
			return fmt.Errorf("unsafe archive entry path: %q", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			if filepath.Base(rel) == binName {
				mode |= 0o755
			}
			if err := writeStreamFile(targetPath, tr, mode); err != nil {
				return err
			}
			extractedCount++
		case tar.TypeSymlink:
			// Only allow safe relative symlinks staying within destBinDir.
			if filepath.IsAbs(hdr.Linkname) {
				return fmt.Errorf("refusing absolute symlink in archive: %q -> %q", hdr.Name, hdr.Linkname)
			}
			resolved := filepath.Join(filepath.Dir(targetPath), hdr.Linkname)
			if !isPathWithinDir(destBinDir, resolved) {
				return fmt.Errorf("refusing escaping symlink in archive: %q -> %q", hdr.Name, hdr.Linkname)
			}
			if goos != "windows" {
				if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
					return err
				}
				_ = os.Remove(targetPath)
				if err := os.Symlink(hdr.Linkname, targetPath); err != nil {
					return err
				}
				extractedCount++
			}
		}
	}

	if extractedCount == 0 {
		return errors.New("tokscale archive contained no files under package/bin/")
	}
	return nil
}

func writeStreamFile(path string, r io.Reader, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, io.LimitReader(r, MaxDownloadBytes)); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func isPathWithinDir(baseDir, targetPath string) bool {
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return false
	}
	absTarget, err := filepath.Abs(targetPath)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func runSmokeTest(ctx context.Context, opts Options, component, binPath string) error {
	if opts.SmokeTest != nil {
		return opts.SmokeTest(ctx, component, binPath)
	}
	sCtx, cancel := context.WithTimeout(ctx, DefaultSmokeTestTimeout)
	defer cancel()
	cmd := exec.CommandContext(sCtx, binPath, "--version")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s --version failed: %w (output: %s)", binPath, err, strings.TrimSpace(string(out)))
	}
	if component == "agent" && !strings.Contains(string(out), "ai-usage-reporter") {
		return fmt.Errorf("unexpected agent --version output: %q", strings.TrimSpace(string(out)))
	}
	return nil
}

func replaceDir(srcDir, dstDir string) error {
	if _, err := os.Stat(dstDir); err == nil {
		backup := dstDir + ".old-" + randomHex(4)
		if err := os.Rename(dstDir, backup); err != nil {
			return fmt.Errorf("move existing version dir aside: %w", err)
		}
		if err := os.Rename(srcDir, dstDir); err != nil {
			_ = os.Rename(backup, dstDir)
			return fmt.Errorf("install version dir: %w", err)
		}
		_ = os.RemoveAll(backup)
		return nil
	}
	return os.Rename(srcDir, dstDir)
}

// SwitchPointer atomically updates the active version pointer.
// On Unix: creates a temporary relative symlink and renames it into place.
// On Windows: writes a single-line relative pointer file and renames it into place.
func SwitchPointer(dataDir, goos, linkName, txtName, relSlashTarget string) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	if goos == "windows" {
		winTarget := strings.ReplaceAll(relSlashTarget, "/", `\`) + "\r\n"
		tmpPath := filepath.Join(dataDir, fmt.Sprintf(".%s.tmp-%s", txtName, randomHex(4)))
		f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		if _, err := f.WriteString(winTarget); err != nil {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			return err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			return err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		dst := filepath.Join(dataDir, txtName)
		if err := os.Rename(tmpPath, dst); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		return nil
	}

	tmpLink := filepath.Join(dataDir, fmt.Sprintf(".%s.tmp-%s", linkName, randomHex(4)))
	if err := os.Symlink(relSlashTarget, tmpLink); err != nil {
		return fmt.Errorf("create temp symlink: %w", err)
	}
	dst := filepath.Join(dataDir, linkName)
	if err := os.Rename(tmpLink, dst); err != nil {
		_ = os.Remove(tmpLink)
		return fmt.Errorf("rename symlink into place: %w", err)
	}
	return nil
}

// PruneVersions removes version directories older than the current version and N-1.
func PruneVersions(dataDir, prefix, currentVer, previousVer string) error {
	versionsDir := paths.VersionsDir(dataDir)
	entries, err := os.ReadDir(versionsDir)
	if err != nil {
		return nil
	}

	keep := make(map[string]bool)
	if currentVer != "" {
		keep[prefix+version.Normalize(currentVer)] = true
	}
	if previousVer != "" {
		keep[prefix+version.Normalize(previousVer)] = true
	}

	type dirEntry struct {
		name    string
		modTime time.Time
	}
	var others []dirEntry
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if strings.Contains(name, ".tmp-") || strings.Contains(name, ".old-") {
			_ = os.RemoveAll(filepath.Join(versionsDir, name))
			continue
		}
		if keep[name] {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		others = append(others, dirEntry{name: name, modTime: info.ModTime()})
	}

	// Keep at least one fallback (N-1) if previousVer wasn't explicitly set.
	sort.Slice(others, func(i, j int) bool {
		return others[i].modTime.After(others[j].modTime)
	})
	keepExtra := 0
	if len(keep) < 2 {
		keepExtra = 2 - len(keep)
	}
	for i, d := range others {
		if i < keepExtra {
			continue
		}
		_ = os.RemoveAll(filepath.Join(versionsDir, d.name))
	}
	return nil
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
