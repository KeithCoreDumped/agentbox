# Agentbox

> **Agentbox is a workspace-aware CLI-to-container runtime for coding agents.**

本仓库是 Agentbox 的私有源码仓库，本文件是开发者入口。面向用户的安装、使用与配置文档在 `docs/user/` 维护，发布时同步到公开仓库 [agentbox-releases](https://github.com/KeithCoreDumped/agentbox-releases)，请到那里阅读，或直接看 [docs/user/README.md](docs/user/README.md)。

## 从源码构建

```bash
make install
```

构建 CLI，安装到 `~/.local/bin`（`BIN_DIR` 可改）并运行 `agentbox setup`。源码构建默认使用 `agentbox-base:dev` 镜像；发布版 CLI 默认使用与版本对应的 `agentbox-base:eE-rR`。`make dist VERSION=vX.Y.Z DEFAULT_IMAGE=...` 生成 `scripts/install.sh` 使用的发布压缩包与 `SHA256SUMS`。

验收需要保留现有 CLI 版本时，`image/build-validation.sh BASE_IMAGE NEW_VALIDATION_TAG [unversioned|REVISION]` 在本地已有的 base 镜像上叠加由当前 checkout 编译的 helper，不下载 CLI 更新；结果带 validation-only label，默认清除 revision label 成为 unversioned 镜像，不是发布环境。tag 须为新 tag，请用全新的测试 workspace。详见脚本头注释。

## Docker E2E

选择与 `environment/epoch` 对应的已发布 revision。以下以 e2-r9 为例，旧 CLI 用于迁移用例。

```bash
(
  set -eu
  tag=e2-r9
  work=$(mktemp -d)
  trap 'rm -f "$work/agentbox-old"; rmdir "$work"' EXIT
  docker pull "ghcr.io/keithcoredumped/agentbox-base:$tag"
  docker pull "ghcr.io/keithcoredumped/agentbox-env:$tag"
  docker pull ghcr.io/keithcoredumped/agentbox-base:e2-r5
  docker pull ghcr.io/keithcoredumped/agentbox-env:e2-r5
  scripts/build-e2e-old-cli.sh "$work/agentbox-old"
  ABX_E2E=1 ABX_E2E_IMAGE="ghcr.io/keithcoredumped/agentbox-base:$tag" \
    ABX_E2E_OLD_CLI="$work/agentbox-old" \
    ABX_E2E_OLD_IMAGE=ghcr.io/keithcoredumped/agentbox-base:e2-r5 \
    go test -count=1 -timeout 30m -tags agentbox_e2e_volume -run '^TestE2E' -v ./internal/container/
)
```

同一个 Docker daemon 上串行运行，测试共用隔离的 `agentbox-e2e-homes-v1` 卷。GitHub Actions 的 `ci` 可手动运行，输入同一个 `image_tag`，覆盖 amd64、arm64 上的 rootful containerd image store 和 rootless Docker。

用 `go test -c` 生成测试二进制时，保留默认的 `container.test` 文件名或 `.test` 后缀。测试进程用此后缀跳过后台 reaper。

## 设计文档

设计文档按组件拆分在 `docs/design/`，从 [overview.md](docs/design/overview.md) 开始阅读，其中的文档索引列出各组件文档：

| 文件 | 内容 |
|---|---|
| [overview.md](docs/design/overview.md) | 定位、边界、平台、代码结构、原则、安全模型、已知限制 |
| [shim-and-routing.md](docs/design/shim-and-routing.md) | shim 机制、host passthrough、递归护栏、routing 判定、版本探测 |
| [workspace.md](docs/design/workspace.md) | workspace 路径一致、canonicalization、identity、容器名与 hostname、labels |
| [container.md](docs/design/container.md) | 容器创建参数、运行目录、HOME volume、可写层、provisioning 与生命周期 |
| [container-user.md](docs/design/container-user.md) | 容器运行用户、passwd 与 ensure-user、sudo、rootless 适配与限制 |
| [grants.md](docs/design/grants.md) | workspace grant 文件、挂载与设备规则、digest 与变更、doctor 检查 |
| [gpu.md](docs/design/gpu.md) | GPU 透传、驱动变化恢复、共享内存、宿主 CUDA Toolkit |
| [session-execution.md](docs/design/session-execution.md) | docker exec 调用、env 转发、loopback 代理隧道、退出码、取消与 reaper、错误与提示 |
| [host-state-and-logging.md](docs/design/host-state-and-logging.md) | 宿主侧状态布局、登记、管理命令约束、执行日志与隐私 |
| [network-proxy.md](docs/design/network-proxy.md) | workspace 网络代理 sidecar 与 API 凭据网关 |
| [agent-config.md](docs/design/agent-config.md) | 各 CLI 的配置桥、凭据、附属文件、OAuth 透传与审批默认 |
| [image.md](docs/design/image.md) | managed 镜像内容、固定入口、版本标识、构建、发布与拉取 |
| [tool-layer.md](docs/design/tool-layer.md) | 统一工具层、包管理器配置、conda 与 uv 共享缓存 |
| [upgrade-and-migration.md](docs/design/upgrade-and-migration.md) | 环境版本与兼容判定、维护命令、保留可写层的替换、跨 epoch 重放、旧状态迁移 |

## 实施计划

计划放在 `docs/plans/`，各计划开头的"状态"一行记录实施与验收进度；验收记录放在本地 `docs/validation/`。

| 计划 | 内容 |
|---|---|
| [260925-agent-config-passthrough.md](docs/plans/260925-agent-config-passthrough.md) | Agent 配置透传(Claude settings / Codex config / 附属配置文件) |
| [260926-config-validation-and-logs.md](docs/plans/260926-config-validation-and-logs.md) | 配置校验、模板生成、会话提示与 `agentbox logs` |
| [260926-grok-build.md](docs/plans/260926-grok-build.md) | Grok Build 支持(与 Claude / Codex 对齐) |
| [260926-host-aligned-user.md](docs/plans/260926-host-aligned-user.md) | 容器内用户名与 $HOME 对齐宿主 |
| [260926-image-toolchain.md](docs/plans/260926-image-toolchain.md) | Managed image 补齐 agent 常用工具 |
| [260926-workspace-grants.md](docs/plans/260926-workspace-grants.md) | Workspace grants(额外挂载与设备)与容器内 sudo |
| [260927-cli-permission.md](docs/plans/260927-cli-permission.md) | Managed 会话审批默认(配置层) |
| [260927-image-build-and-pull.md](docs/plans/260927-image-build-and-pull.md) | Managed image 构建提速与增量拉取 |
| [260927-retain-states.md](docs/plans/260927-retain-states.md) | Agentbox 容器环境升级与状态保留设计 |
| [260927-workspace-cli-home.md](docs/plans/260927-workspace-cli-home.md) | 共享 Docker volume，按 workspace 隔离 CLI HOME |
| [261006-workspace-hostname.md](docs/plans/261006-workspace-hostname.md) | 按 workspace 打标的容器 hostname(statusline 环境指示) |
| [261007-unified-maintenance.md](docs/plans/261007-unified-maintenance.md) | 统一状态检查与环境迁移 |
| [261009-network-proxy-sidecar.md](docs/plans/261009-network-proxy-sidecar.md) | 指定 workspace 容器经 TUN sidecar 走代理(黑白名单、宿主 relay、凭据网关) |
| [261022-gpu-grant.md](docs/plans/261022-gpu-grant.md) | 全量 GPU grant |
| [261022-rootless-deployment.md](docs/plans/261022-rootless-deployment.md) | rootless Docker 部署适配 |
| [261025-package-manager-config.md](docs/plans/261025-package-manager-config.md) | 包管理器配置注入与 conda 复用（仅 Linux） |
| [261025-unified-tool-layer.md](docs/plans/261025-unified-tool-layer.md) | 统一工具层（容器复用宿主 CLI 与日常工具） |
| [261025-uv-shared-cache.md](docs/plans/261025-uv-shared-cache.md) | uv 共享缓存（联合视图与真实硬链接，Linux rootless） |
| [261028-gpu-shared-memory.md](docs/plans/261028-gpu-shared-memory.md) | workspace 共享内存容量（GPU 默认 2 GiB，可选配置） |
| [261029-gpu-cuda-passthrough.md](docs/plans/261029-gpu-cuda-passthrough.md) | GPU workspace 透传宿主 CUDA Toolkit |
| [261029-login-shell-tool-path.md](docs/plans/261029-login-shell-tool-path.md) | 登录 shell 保留工具层 PATH |
| [261029-managed-startup-tool-download.md](docs/plans/261029-managed-startup-tool-download.md) | 工具层缺失处理统一、下载可见，doctor 报告工具缺失 |
| [261029-workspace-venv-interpreter.md](docs/plans/261029-workspace-venv-interpreter.md) | workspace venv 在宿主与容器间通用（共享宿主 uv 托管 Python） |
| [261031-acceptance-fixes.md](docs/plans/261031-acceptance-fixes.md) | 2026-10-31 验收发现的问题修复 |
| [261031-rootless-acceptance.md](docs/plans/261031-rootless-acceptance.md) | 远端 rootless Docker 验收计划 |
| [261102-cli-workspace-unit.md](docs/plans/261102-cli-workspace-unit.md) | 以 workspace 为管理单位的 CLI |
| [261102-config-grant-verbs.md](docs/plans/261102-config-grant-verbs.md) | config 与 grant 动词对称 |
| [261102-container-replacement.md](docs/plans/261102-container-replacement.md) | 容器替换与按来源维护 |
| [261102-cross-epoch-replay.md](docs/plans/261102-cross-epoch-replay.md) | 跨 epoch 重放迁移 |
| [261107-image-pull.md](docs/plans/261107-image-pull.md) | `agentbox pull` 预拉镜像 |
| [261124-public-docs.md](docs/plans/261124-public-docs.md) | 公开文档与 CHANGELOG 随发布自动同步 |

待定计划（尚未实施）放在 `docs/plans/pending/`：

| 计划 | 内容 |
|---|---|
| [261119-container-linger.md](docs/plans/pending/261119-container-linger.md) | 容器空闲自动停止（linger） |
| [261119-netdev-grant.md](docs/plans/pending/261119-netdev-grant.md) | 网卡授权（容器独占） |
| [261119-usb-hotplug.md](docs/plans/pending/261119-usb-hotplug.md) | 按 VID:PID 转发 USB 设备（热插拔） |

## 发布流程（维护者）

版本号 `vE.R.P` 绑定已发布的环境 `eE-rR`：主版本是 compat epoch，次版本是环境 revision，修订号只更新 CLI。tag 不构建镜像，`vE.R.0` 须在 main 上对应环境镜像发布完成后再打。`vE.R.P-alpha.N`、`-beta.N`、`-rc.N` 发布为预发布版本，默认安装不会取到，用 `install.sh --version` 指定后测试，通过后在同一提交打正式 tag。

1. 更新 `docs/user/`：用户可见的变化写入对应文档，并在 `docs/user/CHANGELOG.md` 新增 `## <tag>` 一节（release notes 取自该节）。本地可运行 `scripts/check-user-docs.sh` 检查链接、内部字样与 CHANGELOG 标题。
2. 合入 main。
3. 打 tag 并推送：

   ```bash
   git tag vX.Y.Z && git push origin vX.Y.Z
   ```

`release` workflow 校验 epoch、镜像与 helper 协议并构建 `dist/`，确认 CHANGELOG 有该 tag 一节、`docs/user/` 通过检查后，把 `docs/user/` 整份同步到公开仓库 `main`（有差异时提交一次），再在该提交上创建 release 并上传二进制，预发布标为 prerelease。release 已存在时 workflow 报错退出，不覆盖。workflow 使用 secret `RELEASES_TOKEN`（对公开仓库有 contents:write）。本地不需要 gh，也不手工修改公开仓库。
