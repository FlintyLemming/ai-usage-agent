# ai-usage-reporter

零外部依赖的 Go (`CGO_ENABLED=0`) 单二进制 CLI，将 `tokscale graph` 统计的每日每模型 token 用量上报到 [ai-plan-insight](https://github.com/FlintyLemming/ai-plan-insight) 面板。支持平台一键脚本安装、托管版 `tokscale` 零 Node.js 运行时、服务端驱动的自动更新与失败自动回滚。

## 支持平台

- `darwin-arm64`, `darwin-amd64` (macOS — `launchd`)
- `linux-amd64`, `linux-arm64` (Linux — `systemd --user`)
- `windows-amd64`, `windows-arm64` (Windows — Task Scheduler)

## 一键安装（推荐）

在 `ai-plan-insight` 管理后台生成短期注册令牌，在目标设备粘贴执行：

- **macOS / Linux**:
  ```bash
  curl -fsSL https://<insight-host>/agent/install.sh | bash -s -- --enroll <token>
  ```
- **Windows (PowerShell)**:
  ```powershell
  & ([scriptblock]::Create((irm 'https://<insight-host>/agent/install.ps1'))) -Enroll '<token>'
  ```

安装脚本会自动下载并校验 `ai-usage-reporter` 与对应平台的独立 `tokscale` 二进制，无需预先安装 Python 或 Node.js。

已有配置时，一键安装会停止。更新已安装的版本可运行 `ai-usage-reporter update`。需要更新注册凭据时，使用支持 `--re-enroll` 的客户端运行 `ai-usage-reporter install --enroll <token> --server-url https://<insight-host> --re-enroll --activate`，默认沿用已有设备 ID。

## 手动构建与安装

前置：Go 1.23+（标准库零第三方依赖）。

```bash
CGO_ENABLED=0 go build \
  -ldflags "-s -w -X github.com/FlintyLemming/ai-usage-agent/internal/version.Version=0.1.0" \
  -o ai-usage-reporter \
  ./cmd/ai-usage-reporter
```

### 常用命令

```bash
# 通过注册令牌配置并激活系统定时器
ai-usage-reporter install --enroll <token> --server-url https://<insight-host> --activate

# 或直接通过参数非交互配置
ai-usage-reporter install \
  --insight-url https://<insight-host> \
  --source-id my-laptop \
  --auth-token <secret> \
  --activate

# 执行一次采集与上报（成功退出码 0）；上报逐条事件，旧版 tokscale/服务端自动回退到每日汇总
ai-usage-reporter run [--config PATH]

# 一次性回填本机全部历史事件（默认 since=2000-01-01，until=今天 UTC+8，每 7 天一个 chunk）
ai-usage-reporter backfill [--config PATH] [--since YYYY-MM-DD] [--until YYYY-MM-DD] \
  [--chunk-days 7] [--dry-run] [--yes]

# 查看当前版本、tokscale 路径/版本、配置与最近运行状态
ai-usage-reporter status [--config PATH]

# 手动检查或更新 agent 与托管版 tokscale
ai-usage-reporter update --check
ai-usage-reporter update [--force] [--agent-only | --tokscale-only] [--manifest-url URL]

# 查看版本号与平台
ai-usage-reporter version
ai-usage-reporter --version

# 卸载定时器（加 --purge 同时清理配置、状态与托管二进制）
ai-usage-reporter uninstall [--purge]
```

`--config` 参数支持放在子命令之前或之后（例如 `ai-usage-reporter --config /path/config.json run` 或 `ai-usage-reporter run --config /path/config.json`）。

## 工作原理与路径布局

- **配置文件**: `$XDG_CONFIG_HOME/ai-usage-reporter/config.json`（默认 `~/.config/ai-usage-reporter/config.json`，权限 `0600`）
- **状态目录**: `$XDG_STATE_HOME/ai-usage-reporter`（默认 `~/.local/state/ai-usage-reporter`，包含 `state.json`、`pending.json`、`update.lock`、日志等）
- **托管二进制目录**: `$XDG_DATA_HOME/ai-usage-reporter`（Unix 默认 `~/.local/share/ai-usage-reporter`，Windows 默认 `%LOCALAPPDATA%\ai-usage-reporter`，可通过 `config.json` 中的 `data_dir` 覆盖）：
  - `versions/agent-<ver>/ai-usage-reporter[.exe]`
  - `versions/tokscale-<ver>/bin/tokscale[.exe]`（含同目录依赖库如 `libFoundationModels.dylib`）
  - Unix 符号链接 `current` / `tokscale-current`；Windows 指针文件 `current.txt` / `tokscale-current.txt`
- **时区锁定（UTC+8 / `Asia/Shanghai`）**：`install` 和每次 `run` 调用 `tokscale` 前都会无损原子更新本机 `tokscale` 的 `settings.json`，强制将 `scanner.bucketTimezone` 锁定为 `"Asia/Shanghai"`（保留其他全部配置项；文件损坏时拒绝覆盖并报错），同时 `--since` 与 `reported_at` 统一按 UTC+8 计算，与 `ai-plan-insight` 中台完全对齐。

### `tokscale` 解析顺序

1. 若 `config.json` 显式设置了非空且非 `"npx"` 的 `tokscale_bin`，使用 `[tokscale_bin, ...tokscale_args, "--since", YYYY-MM-DD]`（默认子命令为 `events --json --no-spinner`；旧版回退路径为 `graph`）。
2. 否则若存在托管版 `<data_dir>/tokscale-current/bin/tokscale[.exe]`，直接调用 `[managed_bin, "events", "--json", "--no-spinner", "--since", YYYY-MM-DD]`（旧版回退路径为 `graph`）。
3. 否则回退到 `npx tokscale@latest events --json --no-spinner --since YYYY-MM-DD`（自动设置 `npm_config_yes=true`；旧版回退路径为 `graph`）。
4. 若 `tokscale` 不支持 `events` 子命令（旧版二进制）或服务端 `/api/usage/events` 返回 404/405，`run` 会打印 `WARN reporter:` 并回退到原有 `graph` → `/api/usage/report` 每日汇总路径。

### 事件上报与回填

- `run` 每次以 `events --json --since <今天 UTC+8 - event_lookback_days>`（`event_lookback_days` 默认 `2`，校验 >= 1）导出逐条消息事件并 POST 到 `<insight_url>/api/usage/events`，按 2000 条或约 2 MB 自动分批；服务端按 `(source_id, eventKey)` 幂等，因此不使用 `pending.json` 重试队列，失败后下次运行重发即可。
- `backfill` 用于把本机全部历史一次性回填到事件库：按 `--chunk-days`（默认 7）逐段调用 `events --since/--until` 并上传。`--dry-run` 输出各日期与模型的 old/new 差异摘要且不写入（同时给出 `--yes` 时 `--dry-run` 优先）；真实写入必须显式 `--yes`（或在交互终端确认），且不改动 `state.json` / 更新状态。dry-run 请求按 UTC+8 日期整日分片（单个日期无论事件数多少都只在一个请求中预览），避免服务端无状态整日预览被重复累加。

### 自更新与回滚

- 每次 `run` 上报成功后，若服务端响应包含 `update` 指令且 `auto_update` 为 `true`，会获取 `manifest.json`，校验 SHA-256 / SHA-512（缺失校验和则拒绝安装），解压后执行 `--version` 冒烟测试，再原子切换版本指针。
- 自动更新过程中的任何错误都不会影响 `run` 的 `0` 退出码，并记录指数退避。
- 若新版本在首次成功运行前连续失败 3 次，自动将指针回滚到上一版本。

## 退出码

| 退出码 | 含义 |
|---|---|
| 0 | 成功（包括 contributions 为空） |
| 2 | 配置校验失败或参数错误 |
| 3 | `tokscale` / `npx` 缺失或不可执行 |
| 4 | `tokscale` 非零退出或超时（240s） |
| 5 | `tokscale` 输出不是合法 JSON |
| 6 | `ai-plan-insight` 不可达或超时 |
| 7 | `ai-plan-insight` 返回非 2xx |

## 测试与发布

```bash
go vet ./...
go test -race -v ./...
```

推送形如 `v1.0.0` 的 Git Tag 即可触发 `.github/workflows/release.yml`，自动交叉编译全部 6 个目标平台并发布包含 `checksums.txt` 的 GitHub Release。
