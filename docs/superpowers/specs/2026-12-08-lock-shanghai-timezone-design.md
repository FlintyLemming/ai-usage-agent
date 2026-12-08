# Lock Tokscale & Reporter Timezone to Asia/Shanghai

## Intent & Why

`ai-plan-insight` stores and renders daily model token usage in UTC+8 (`Asia/Shanghai`). `tokscale` pins `scanner.bucketTimezone` on first run and never updates it afterwards. When a device is temporarily in another timezone (e.g. `Asia/Tokyo`, UTC+9) during `tokscale`'s first run, usage generated after 23:00 Beijing time is permanently bucketed into the next calendar day.

`ai-usage-agent` should force `tokscale`'s bucketing timezone and its own date anchoring (`--since`, `reported_at`) to `Asia/Shanghai` (UTC+8) so newly installed and auto-updated devices stay aligned with `ai-plan-insight` without touching `ai-plan-insight`'s install scripts.

## Goals, Non-Goals, and Anti-Goals

- **Goals:**
  - Force `scanner.bucketTimezone = "Asia/Shanghai"` in `tokscale`'s `settings.json` during `install` and before every `run` collection.
  - Anchor `ai-usage-agent`'s `--since` and `reported_at` dates to UTC+8 (`Asia/Shanghai`) so day boundaries and freeze watermarks match `tokscale` and `ai-plan-insight` even on machines in other timezones.
  - Preserve every other field, value, and symlink in `settings.json` losslessly and atomically.
- **Non-Goals:**
  - Do not modify `ai-plan-insight`'s `install.sh` or `install.ps1` (which disallow `jq`/`python` and already invoke `ai-usage-reporter install`).
  - Do not introduce a configurable timezone flag or `config.json` field.
  - Do not isolate or override `TOKSCALE_CONFIG_DIR` (which also stores `antigravity-cache`, `cursor-cache`, `amp-cache`, `trae-cache`, `warp-cache`, and `recovered-usage-v1.json`).
- **Anti-Goals:**
  - Never overwrite or wipe a corrupt/unparseable `settings.json` with defaults.
  - Never silently continue collecting/uploading under the wrong timezone if locking `settings.json` fails.

## Constraints

- Go 1.23, standard library only (`CGO_ENABLED=0`, zero external dependencies).
- Must not depend on OS tzdata (`time.LoadLocation("Asia/Shanghai")` fails on minimal Windows/container hosts without zoneinfo); use `time.FixedZone("Asia/Shanghai", 8*3600)` for Go date calculations while writing the canonical IANA string `"Asia/Shanghai"` into `tokscale`'s `settings.json`.
- Follow `tokscale`'s exact cross-platform config path resolution:
  1. `TOKSCALE_CONFIG_DIR` if non-empty (hermetic, skips macOS legacy fallback).
  2. macOS: `$HOME/.config/tokscale/settings.json` (if missing, seed from legacy `$HOME/Library/Application Support/tokscale/settings.json` when present).
  3. Windows: `%APPDATA%\tokscale\settings.json`.
  4. Linux / other Unix: `$XDG_CONFIG_HOME/tokscale/settings.json` (when absolute) else `$HOME/.config/tokscale/settings.json`.

## Approaches Considered

- **Approach A (Selected):** Perform lossless atomic `settings.json` locking inside Go `ai-usage-agent` (`install` + before `tokscale` in `Collect`) and anchor `--since`/`reported_at` to UTC+8. Covers both fresh installs (via `install.sh`/`install.ps1` calling `ai-usage-reporter install`) and existing fleet devices (via auto-update), with safe native Go JSON handling.
- **Approach B (Rejected):** Also mutate `settings.json` or pass timezone flags from `ai-plan-insight`'s `install.sh`/`install.ps1`. Pure bash without `jq`/`python` risks corrupting existing JSON, and install-script edits do not fix already-enrolled devices.

## Decisions & Builder Scope

- Add `internal/tokscalesettings` package for path resolution and atomic, idempotent, symlink-preserving `EnsureShanghaiTimezone`.
- Invoke locking in `installer.Install` (after config write, before scheduler activation) and in `collector.Collect` (after binary resolution, before running `tokscale`, returning `*CollectorError` with exit code 4 on failure).
- Update `collector.SinceDate`, `collector.LocalToday`, tests, and `README.md`.
