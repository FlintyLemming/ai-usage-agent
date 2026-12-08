# Lock Tokscale & Reporter Timezone to Asia/Shanghai Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Force `ai-usage-agent` to lock `tokscale`'s `scanner.bucketTimezone` to `"Asia/Shanghai"` during `install` and before every `run`, and anchor `--since` / `reported_at` dates to UTC+8 (`Asia/Shanghai`).

**Architecture:** Introduce a dedicated standard-library-only package `internal/tokscalesettings` that mirrors `tokscale`'s cross-platform `settings.json` path rules and updates `scanner.bucketTimezone` losslessly via `map[string]json.RawMessage` and atomic rename. Wire it into `collector.Collect` and `installer.Install`, and switch `collector.SinceDate` / `collector.LocalToday` to a fixed UTC+8 zone (`time.FixedZone("Asia/Shanghai", 8*3600)`).

**Tech Stack:** Go 1.23 (`CGO_ENABLED=0`, standard library only), `go test`, `go vet`.

**Spec:** [docs/superpowers/specs/2026-12-08-lock-shanghai-timezone-design.md](../specs/2026-12-08-lock-shanghai-timezone-design.md)

## Global Constraints

- Go 1.23, zero third-party dependencies (`go.mod` stays stdlib-only, `CGO_ENABLED=0` cross-compiles cleanly for all 6 CI targets).
- Write exact IANA name `"Asia/Shanghai"` into `settings.json` (`scanner.bucketTimezone`); compute Go dates using `time.FixedZone("Asia/Shanghai", 8*3600)` (no `time.LoadLocation` dependency on host tzdata).
- Never isolate or set `TOKSCALE_CONFIG_DIR` when spawning `tokscale`.
- Never overwrite corrupt/unparseable `settings.json` (or corrupt legacy macOS `settings.json`).
- Do not modify `ai-plan-insight` install scripts.
- All new unit tests must be hermetic (never touch the host's real `settings.json`) and pass natively on both Windows and Linux.

## Review Focus

- Corrupt `settings.json` (invalid JSON, JSON array/scalar root, or non-object `"scanner"` value) returns an error and leaves the original file bytes untouched -> tested in Task 1.
- Idempotent no-op when `scanner.bucketTimezone` is already `"Asia/Shanghai"`: returns `changed == false` and does not rewrite the file (bytes and mtime unchanged) -> tested in Task 1.
- macOS legacy fallback (`~/Library/Application Support/tokscale/settings.json` present while `~/.config/tokscale/settings.json` absent): migrates existing settings into `~/.config/tokscale/settings.json` with `bucketTimezone: "Asia/Shanghai"`, and refuses to shadow a corrupt legacy file -> tested in Task 1.
- Symlinked `settings.json`: writes atomically to the symlink target so the symlink itself is preserved -> tested in Task 1.
- Host clock in non-UTC+8 zones (both west like PDT `-07:00` and east like JST `+09:00` past 00:00) produces the exact `Asia/Shanghai` calendar date for `SinceDate` and `LocalToday` -> tested in Task 2.

---

### Task 1: Add `internal/tokscalesettings` package for lossless atomic timezone locking

**Files:**
- Create: `internal/tokscalesettings/settings.go`
- Test: `internal/tokscalesettings/settings_test.go`

**Interfaces:**
- Consumes: Go standard library only (`encoding/json`, `errors`, `fmt`, `os`, `path/filepath`, `runtime`, `strings`).
- Produces:
  - `const LockedTimezone = "Asia/Shanghai"`
  - `type Options struct { GOOS string; HomeDir string; Env func(string) string; ConfigDir string }`
  - `func ResolvePaths(opts Options) (primary string, legacyMacOS string)`
  - `func EnsureBucketTimezone(timezone string, opts Options) (changed bool, path string, err error)`
  - `func EnsureShanghaiTimezone(opts Options) (changed bool, path string, err error)`

- [ ] **Step 1: Write failing tests in `internal/tokscalesettings/settings_test.go`**

Cover:
- `TestResolvePathsCrossPlatform`:
  - `ConfigDir` override wins over env and returns empty `legacyMacOS`.
  - `TOKSCALE_CONFIG_DIR` env override wins over platform defaults and returns empty `legacyMacOS`.
  - `darwin` returns `<home>/.config/tokscale/settings.json` and legacy `<home>/Library/Application Support/tokscale/settings.json`.
  - `windows` uses `%APPDATA%\tokscale\settings.json` when `HomeDir == ""`, and `<HomeDir>\AppData\Roaming\tokscale\settings.json` when `HomeDir != ""`.
  - `linux` uses `$XDG_CONFIG_HOME/tokscale/settings.json` when absolute and `HomeDir == ""`, ignores relative `XDG_CONFIG_HOME`, and falls back to `<home>/.config/tokscale/settings.json`.
- `TestEnsureShanghaiTimezoneCreatesMissingFile`: creates parent dir and writes `{"scanner":{"bucketTimezone":"Asia/Shanghai"}}`, returns `changed == true`.
- `TestEnsureShanghaiTimezoneUpdatesAndPreservesAllOtherFields`: starts with a full `tokscale` JSON containing `"bucketTimezone": "Asia/Tokyo"`, `colorPalette`, `opencodeDbPaths`, `extraScanPaths`, `modelAliases`, `autosubmit`, large numbers, and an unknown top-level key `"customKeep": 1234567890123456789`; asserts `changed == true`, `scanner.bucketTimezone == "Asia/Shanghai"`, and all other fields & numeric values survive intact.
- `TestEnsureShanghaiTimezoneNoOpWhenAlreadyLocked`: writes a file with compact JSON `{"colorPalette":"blue","scanner":{"bucketTimezone":"Asia/Shanghai"}}`, records exact bytes and `ModTime` (backdated by 2s), calls `EnsureShanghaiTimezone`; asserts `changed == false`, exact original bytes unchanged, and `ModTime` unchanged.
- `TestEnsureShanghaiTimezoneRefusesCorruptFiles`: subtests for invalid JSON (`{broken`), non-object root (`[]`), and non-object `scanner` (`{"scanner":"oops"}`); asserts error returned and original file bytes unchanged.
- `TestEnsureShanghaiTimezoneMacOSLegacyFallback`:
  - valid legacy file at `<home>/Library/Application Support/tokscale/settings.json` with `colorPalette: "purple"` and `bucketTimezone: "Asia/Tokyo"` while primary absent -> writes `<home>/.config/tokscale/settings.json` with `colorPalette: "purple"` and `bucketTimezone: "Asia/Shanghai"`, returns `changed == true`.
  - corrupt legacy file while primary absent -> returns error and does NOT create primary file.
- `TestEnsureShanghaiTimezonePreservesSymlink`: creates real target file + symlink `settings.json -> target`; if `os.Symlink` fails on Windows due to privilege, `t.Skip`; asserts symlink remains a symlink (`os.Lstat` has `os.ModeSymlink`) and target file is updated to `"Asia/Shanghai"`.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test -v ./internal/tokscalesettings/...`
Expected: FAIL (package/symbols do not exist yet).

- [ ] **Step 3: Implement `internal/tokscalesettings/settings.go`**

Implement `LockedTimezone`, `Options`, `ResolvePaths`, `EnsureBucketTimezone`, and `EnsureShanghaiTimezone`:
- `ResolvePaths`: match `tokscale-core/src/paths.rs` (`TOKSCALE_CONFIG_DIR` -> `darwin` `$HOME/.config/tokscale` + legacy `Library/Application Support/tokscale` -> `windows` `HomeDir/AppData/Roaming` if `HomeDir` explicit else `%APPDATA%` / `os.UserConfigDir()` -> `linux` absolute `$XDG_CONFIG_HOME` when `HomeDir` empty else `$HOME/.config`).
- `EnsureBucketTimezone`:
  - Read `primary` (falling back to `legacyMacOS` only if `primary` is `os.ErrNotExist` and `legacyMacOS != ""`).
  - Parse root as `map[string]json.RawMessage`; parse `scanner` (default empty map if absent or JSON `null`) as `map[string]json.RawMessage`. Reject non-object JSON at either level without modifying disk.
  - If `primary` already existed and `scanner["bucketTimezone"]` unmarshals to a string equal to `timezone`, return `(false, primary, nil)`.
  - Update `scanner["bucketTimezone"]`, marshal `scanner` back into `root["scanner"]`, indent root with `"  "` + `"\n"`.
  - Resolve symlink target on `primary` when `os.Lstat` reports `ModeSymlink` and `filepath.EvalSymlinks` resolves to an existing regular file.
  - Preserve existing file mode if `writeTarget` exists (default `0o644`), create parent directory (`0o755`), stage temp file in `filepath.Dir(writeTarget)`, `Write`, `Sync`, `Close`, `os.Rename` atomically (removing temp file on failure).

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -v ./internal/tokscalesettings/...`
Expected: PASS (all tests in `internal/tokscalesettings` green; `go vet ./internal/tokscalesettings/...` clean).

- [ ] **Step 5: Commit**

```bash
git add internal/tokscalesettings/settings.go internal/tokscalesettings/settings_test.go
git commit -m "feat: add lossless tokscale settings timezone locker"
```

---

### Task 2: Lock timezone before `tokscale` invocation and anchor reporter dates to UTC+8

**Files:**
- Modify: `internal/collector/collector.go:40-150`
- Modify: `internal/collector/collector_test.go`
- Modify: `internal/cli/cli_test.go:33-78`

**Interfaces:**
- Consumes: `tokscalesettings.EnsureShanghaiTimezone(opts tokscalesettings.Options) (bool, string, error)` from Task 1.
- Produces:
  - `var ShanghaiLocation = time.FixedZone("Asia/Shanghai", 8*3600)` in `internal/collector`
  - `Options.TokscaleConfigDir string` in `internal/collector`
  - `SinceDate(lookbackDays int, now time.Time) string` anchored to `ShanghaiLocation`
  - `LocalToday(now time.Time) string` anchored to `ShanghaiLocation`

- [ ] **Step 1: Write/update failing tests in `internal/collector/collector_test.go` and `internal/cli/cli_test.go`**

In `internal/collector/collector_test.go`:
- Update `TestSinceDateAndLocalTodayTimezone` to assert UTC+8 conversion across both negative and positive offsets:
  - `2026-08-30 20:12:00 PDT (-07:00)` = `2026-08-31 11:12:00+08:00` -> `LocalToday == "2026-08-31"`, `SinceDate(0) == "2026-08-31"`, `SinceDate(90) == "2026-06-02"`.
  - `2026-12-08 00:30:00 JST (+09:00)` = `2026-12-07 23:30:00+08:00` -> `LocalToday == "2026-12-07"`, `SinceDate(0) == "2026-12-07"`.
- Add `TestCollectLocksTokscaleTimezoneBeforeRunning`:
  - Uses `TokscaleConfigDir: t.TempDir()` containing `settings.json` with `"bucketTimezone": "Asia/Tokyo"` and an extra field `"colorPalette": "green"`.
  - Uses `GOOS: runtime.GOOS` and a temp executable binary + stub `Runner` that reads `settings.json` **inside the runner callback** and verifies `scanner.bucketTimezone == "Asia/Shanghai"` and `"colorPalette": "green"` BEFORE `tokscale` executes, AND verifies `TOKSCALE_CONFIG_DIR` was NOT injected into `env`.
- Add `TestCollectFailsAndDoesNotRunTokscaleOnCorruptSettings`:
  - Writes `{invalid` to `settings.json` inside `TokscaleConfigDir: t.TempDir()`.
  - Calls `Collect` with a `Runner` that fails the test if invoked.
  - Asserts `Collect` returns `*CollectorError` with `ExitCode == 4` and leaves `settings.json` unchanged.
- Pass `TokscaleConfigDir: t.TempDir()` in existing `Collect` test calls (`TestResolutionOrderManagedPreferredOverNPX`, `TestFallbackNPXSetsNonInteractiveEnvAndPreservesTZ`, `TestCollectorErrorCodes`) so no test touches host `settings.json`.

In `internal/cli/cli_test.go`:
- Update `TestConfigFlagBeforeAndAfterSubcommand` (line 63): with `Now` at `2026-08-30 20:12 PDT (-07:00)`, assert `reportedAt == "2026-08-31"` (Asia/Shanghai UTC+8 day).

- [ ] **Step 2: Run targeted tests to verify they fail**

Run: `go test -v ./internal/collector -run "TestSinceDateAndLocalTodayTimezone|TestCollectLocksTokscaleTimezoneBeforeRunning|TestCollectFailsAndDoesNotRunTokscaleOnCorruptSettings"` and `go test -v ./internal/cli -run TestConfigFlagBeforeAndAfterSubcommand`
Expected: FAIL (dates still use host offset, `TokscaleConfigDir` field missing, `settings.json` not locked).

- [ ] **Step 3: Implement changes in `internal/collector/collector.go`**

- Define `var ShanghaiLocation = time.FixedZone("Asia/Shanghai", 8*3600)`.
- Add `TokscaleConfigDir string` field to `Options`.
- Update `SinceDate` and `LocalToday` to convert `now.In(ShanghaiLocation)` before formatting `"2006-01-02"` (and update doc comments accordingly).
- In `Collect`, right after `ResolveInvocation` succeeds and before invoking `runner`, call `tokscalesettings.EnsureShanghaiTimezone(tokscalesettings.Options{GOOS: opts.GOOS, ConfigDir: opts.TokscaleConfigDir})`. On error, return `nil, &CollectorError{Message: fmt.Sprintf("lock tokscale timezone: %v", err), ExitCode: 4}`.

- [ ] **Step 4: Run tests to verify they pass**

Run:
- `go test -v ./internal/collector -run "TestSinceDateAndLocalTodayTimezone|TestCollectLocksTokscaleTimezoneBeforeRunning|TestCollectFailsAndDoesNotRunTokscaleOnCorruptSettings|TestResolutionOrderWindowsPointerFile"`
- `go test -v ./internal/cli/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/collector/collector.go internal/collector/collector_test.go internal/cli/cli_test.go
git commit -m "feat: lock tokscale timezone and anchor collector dates to Asia/Shanghai"
```

---

### Task 3: Lock `tokscale` timezone during `installer.Install` and update docs

**Files:**
- Modify: `internal/installer/installer.go:335-375`
- Modify: `internal/installer/installer_test.go`
- Modify: `README.md`

**Interfaces:**
- Consumes: `tokscalesettings.EnsureShanghaiTimezone(opts tokscalesettings.Options) (bool, string, error)` from Task 1.
- Produces: `installer.Install` guarantees `tokscale`'s `settings.json` has `scanner.bucketTimezone = "Asia/Shanghai"` before activating scheduler units.

- [ ] **Step 1: Write failing tests in `internal/installer/installer_test.go`**

- Add `TestInstallLocksTokscaleTimezone`:
  - Sets `t.Setenv("TOKSCALE_CONFIG_DIR", "")` so ambient env never leaks.
  - Subtests for `linux`, `darwin`, and `windows`:
    - Pre-seeds `<expected-tokscale-dir>/settings.json` with `{"colorPalette":"purple","scanner":{"bucketTimezone":"Asia/Tokyo"}}`.
    - Calls `Install` (without `--activate`) with `HomeDir: home`, `Platform: plat`.
    - Asserts `settings.json` now has `"bucketTimezone": "Asia/Shanghai"` and preserves `"colorPalette": "purple"`.
- Add `TestInstallFailsOnCorruptTokscaleSettings`:
  - Sets `t.Setenv("TOKSCALE_CONFIG_DIR", "")`, writes `{corrupt` to `<home>/.config/tokscale/settings.json`.
  - Calls `Install` with `Platform: "linux"`, `HomeDir: home`.
  - Asserts `Install` returns non-nil error and leaves `{corrupt` untouched.
- In existing `installer_test.go` tests (`TestEnrollAndInstallLinuxWithSpacesAndActivate`, `TestInstallDarwinPlistAndActivate`, `TestInstallWindowsTaskBatVbsAndUTF16XML`, `TestPlainInstallPreservesExistingConfig`), add `t.Setenv("TOKSCALE_CONFIG_DIR", "")` so none can be redirected by an ambient `TOKSCALE_CONFIG_DIR` env var.

- [ ] **Step 2: Run targeted tests to verify they fail**

Run: `go test -v ./internal/installer -run "TestInstallLocksTokscaleTimezone|TestInstallFailsOnCorruptTokscaleSettings"`
Expected: FAIL (`Install` does not touch `settings.json` yet).

- [ ] **Step 3: Implement timezone locking in `internal/installer/installer.go` and document in `README.md`**

- In `installer.Install`, after config setup and before `writeUnitFiles` / `activateScheduler`, call:
  ```go
  if _, _, err := tokscalesettings.EnsureShanghaiTimezone(tokscalesettings.Options{
      GOOS:    plat,
      HomeDir: opts.HomeDir,
  }); err != nil {
      return nil, fmt.Errorf("lock tokscale timezone: %w", err)
  }
  ```
  (Note: pass `opts.HomeDir`, NOT defaulted `homeDir`, so production installs honor `%APPDATA%` on Windows and `$XDG_CONFIG_HOME` on Linux while explicit `opts.HomeDir` overrides stay isolated in tests.)
- Update `README.md` under `## 工作原理与路径布局` to add a brief bullet explaining that `install` and every `run` automatically lock `tokscale`'s `scanner.bucketTimezone` and agent date boundaries (`--since` / `reported_at`) to `Asia/Shanghai` (UTC+8) while preserving all other fields in `settings.json`.

- [ ] **Step 4: Run verification suite (`go vet`, tests, and 6-target cross-compilation)**

Run:
- `go vet ./...`
- `go test -v ./internal/tokscalesettings/... ./internal/cli/... ./internal/config/... ./internal/mapper/... ./internal/state/... ./internal/uploader/...`
- `go test -v ./internal/installer -run "TestInstallDarwinPlistAndActivate|TestInstallWindowsTaskBatVbsAndUTF16XML|TestPlainInstallPreservesExistingConfig|TestInstallLocksTokscaleTimezone|TestInstallFailsOnCorruptTokscaleSettings"`
- `go test -v ./internal/collector -run "TestResolutionOrderWindowsPointerFile|TestSinceDateAndLocalTodayTimezone|TestCollectLocksTokscaleTimezoneBeforeRunning|TestCollectFailsAndDoesNotRunTokscaleOnCorruptSettings"`
- `go test ./...` (report exact pass/fail results, explicitly noting pre-existing Windows-only Unix symlink/`#!/bin/sh` failures vs Linux CI if running on Windows; run Linux `go test -race -v ./...` in WSL/Docker if available).
- Cross-compile all 6 targets with `CGO_ENABLED=0` (`darwin/arm64`, `darwin/amd64`, `linux/amd64`, `linux/arm64`, `windows/amd64`, `windows/arm64`).

- [ ] **Step 5: Commit**

```bash
git add internal/installer/installer.go internal/installer/installer_test.go README.md
git commit -m "feat: lock tokscale timezone during install and document UTC+8 behavior"
```
