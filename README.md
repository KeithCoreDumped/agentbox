# Agentbox

> **Agentbox is a workspace-aware CLI-to-container runtime for coding agents.**

设计文档已按主题拆分到 `docs/design/`,从 `00-overview.md` 开始阅读:

| 文件 | 内容 |
|---|---|
| [00-overview.md](docs/design/00-overview.md) | 定位、边界、平台、架构、MVP 验收、开发顺序、已知限制 |
| [01-shim-and-routing.md](docs/design/01-shim-and-routing.md) | shim 机制、host passthrough、递归护栏、routing 判定、版本探测 |
| [02-workspace-and-container.md](docs/design/02-workspace-and-container.md) | workspace 规范化、容器身份、镜像、provisioning、文件系统、凭据、审批默认、profile |
| [03-session-execution.md](docs/design/03-session-execution.md) | docker exec 调用、env 转发、退出码、取消与 reaper、错误行为 |
| [04-host-state-and-logging.md](docs/design/04-host-state-and-logging.md) | host 侧状态布局、锁、执行日志与隐私 |
| [05-aionui-integration.md](docs/design/05-aionui-integration.md) | 对 AionUI/AionCore 的实测结论及其对设计的约束 |

进行中的实施计划放在 `docs/plans/`,例如 [260927-cli-permission.md](docs/plans/260927-cli-permission.md)(managed 会话审批默认)、[260927-retain-states.md](docs/plans/260927-retain-states.md)(容器环境升级与状态保留)、[260927-workspace-cli-home.md](docs/plans/260927-workspace-cli-home.md)(按 workspace 隔离容器 CLI HOME)、[261006-workspace-hostname.md](docs/plans/261006-workspace-hostname.md)(按 workspace 打标的容器 hostname)、[260926-workspace-grants.md](docs/plans/260926-workspace-grants.md)(workspace grants 与容器内 sudo)、[260925-agent-config-passthrough.md](docs/plans/260925-agent-config-passthrough.md)(Claude/Codex 配置与附属文件透传)、[260926-grok-build.md](docs/plans/260926-grok-build.md)(Grok Build 与 Claude / Codex 对齐)、[260926-image-toolchain.md](docs/plans/260926-image-toolchain.md)(managed 镜像补齐常用工具)。

统一检查、诊断与迁移的后续方案见 [261007-unified-maintenance.md](docs/plans/261007-unified-maintenance.md)（待实施）。

全量 GPU 授权计划见 [261022-gpu-grant.md](docs/plans/261022-gpu-grant.md)（待实施；`gpu = true` 共享全部 GPU）。

rootless Docker 部署适配见 [261022-rootless-deployment.md](docs/plans/261022-rootless-deployment.md)（方案待验证；当前 rootless 部署阻塞）。

本版本不接管旧格式容器或状态。全新安装步骤见 [docs/install-fresh.md](docs/install-fresh.md)。

实现者应先读 `00`,再按 `00` 第 8 节的开发顺序逐个模块阅读对应文档。

## 使用

`make install` 会安装 CLI 和 shim，并在首次安装时生成注释形式的全局配置模板；再次安装不会覆盖已编辑的配置。用 `agentbox config path` 查看路径，编辑后运行 `agentbox config check`。`agentbox config show` 会显示生效配置及默认值或文件来源。

在工作目录执行 `agentbox manage .` 会登记 workspace 并生成 grant 模板。需要额外挂载或设备时，在首次运行前编辑输出的 grant 文件。已有容器的 grant 或 create 参数变更需运行 `agentbox upgrade`(commit 当前可写层后再创建新代)。兼容的组件升级用 `agentbox upgrade`，跨基础环境用 `agentbox upgrade --rebuild`。`agentbox status` 显示可用性、待升级项和下一步命令，`--details` 展开版本、挂载、HOME 和 generation。`agentbox doctor` 只读检查全局环境和全部 managed workspace，诊断过程不启动容器。CLI 更新后手动运行 doctor，不自动迁移。

`agentbox upgrade --all` 逐个升级，忙碌或失败的 workspace 不影响后续处理；任何失败都会令最终退出码非零。upgrade 不拉取镜像，先手动运行 `agentbox image pull` 获取镜像与 manifest。跨 epoch 或 unversioned 切换到发布环境须 `--rebuild`，旧可写层不合并；新挂载遮蔽文件须 `--allow-shadow`；覆盖用户安装的更高版本组件须 `--overwrite-components`。原地组件迁移保留容器 ID，创建参数变化通过快照创建新代，旧代始终保留。

`agentbox reset [PATH]` 用当前配置创建新代，放弃旧可写层、不做快照；旧代保留，HOME、workspace 和 grant 数据保留。用 `agentbox rollback --generation N [PATH]` 切回旧代。`agentbox prune [PATH|--all]` 显式回收旧代及不再引用的快照，`--keep N` 保留最新 N 个旧代，或 `--generation N` 指定一代；活动代及未完成操作依赖受保护，HOME 历史不随回收删除。未完成维护由 status 显示阶段、原因和恢复命令；重试同一维护命令即可续做。

managed 会话遇到配置错误会以状态码 95 退出，并提示 `agentbox config check` 或 `agentbox status --details`。未登记的目录仍运行宿主 CLI。用 `agentbox logs --last` 查看最近调用，`agentbox logs <exec-id>` 查看详情，`agentbox logs -f` 跟随 AionUI 等后台调用。

每个 managed workspace 的 Claude / Codex / Grok 历史写在 Docker volume `agentbox-homes-v1` 的独立子目录里，`agentbox rm` 只删容器。`status --details` 显示卷名与子路径。旧共享 profile 卷不迁移，需保留或导出其数据后按 fresh install 文档处理。确认无需旧历史后，先用 `docker ps -a --filter volume=agentbox-home-<profile>` 确认没有容器引用，再运行 `docker volume rm agentbox-home-<profile>`；见 [清理步骤](docs/plans/260927-workspace-cli-home.md#5-旧共享卷清理未发布版本)。先停止相关容器；备份单个 workspace 用 `agentbox home export`，整卷用 `agentbox home backup`。`agentbox home import --replace --id ID` 可整份替换已停止 workspace 的 HOME，归档中没有的旧文件会消失，不合并。最后一个容器删除后，`docker volume prune --all` 仍可能删掉全部历史。

managed 容器的 hostname 是 `managed-<project>`(非 default profile 时为 `managed-<project>-<profile>`)。在 statusline 里加一个显示 hostname 的部件，宿主会话显示真实主机名，managed 会话显示 `managed-<project>`，两边用同一份配置。此前创建的容器在 `list` / `status --details` / `doctor` 中标 `stale-hostname`，随下一次必要的新代创建生效，不单独触发重建。

* Claude(ccstatusline):在 ccstatusline TUI 中添加 Custom Command 部件，命令填 `hostname`;或在宿主 `~/.config/ccstatusline/settings.json` 的部件列表中加入 `{ "id": "9", "type": "custom-command", "commandPath": "hostname", "color": "red" }`(`id` 取未占用的值)。下次 exec 时自动复制进容器。
* Codex:宿主 `~/.codex/config.toml` 的 `tui.status_line` 中加入内置条目 `"hostname"`,例如 `status_line = ["hostname", "model-with-reasoning", "context-used"]`(放在 `[tui]` 下)。
* Grok:宿主 `~/.grok/config.toml` 中设置命令型 status line。命令型可能替换 builtin 部件，加入前请确认:
  ```toml
  [ui.status_line]
  type = "command"
  command = "hostname"
  ```
