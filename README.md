# Agentbox

> **Agentbox is a workspace-aware CLI-to-container runtime for coding agents.**

设计文档已按主题拆分到 `docs/design/`,从 `00-overview.md` 开始阅读:

| 文件 | 内容 |
|---|---|
| [00-overview.md](docs/design/00-overview.md) | 定位、边界、平台、架构、MVP 验收、开发顺序、已知限制 |
| [01-shim-and-routing.md](docs/design/01-shim-and-routing.md) | shim 机制、host passthrough、递归护栏、routing 判定、版本探测 |
| [02-workspace-and-container.md](docs/design/02-workspace-and-container.md) | workspace 规范化、容器身份、镜像、provisioning、文件系统、凭据、profile |
| [03-session-execution.md](docs/design/03-session-execution.md) | docker exec 调用、env 转发、退出码、取消与 reaper、错误行为 |
| [04-host-state-and-logging.md](docs/design/04-host-state-and-logging.md) | host 侧状态布局、锁、执行日志与隐私 |
| [05-aionui-integration.md](docs/design/05-aionui-integration.md) | 对 AionUI/AionCore 的实测结论及其对设计的约束 |

进行中的实施计划放在 `docs/plans/`,例如 [260926-workspace-grants.md](docs/plans/260926-workspace-grants.md)(workspace grants 与容器内 sudo)、[260925-agent-config-passthrough.md](docs/plans/260925-agent-config-passthrough.md)(Claude/Codex 配置与附属文件透传)、[260926-grok-build.md](docs/plans/260926-grok-build.md)(Grok Build 与 Claude / Codex 对齐)、[260926-image-toolchain.md](docs/plans/260926-image-toolchain.md)(managed 镜像补齐常用工具)。

实现者应先读 `00`,再按 `00` 第 8 节的开发顺序逐个模块阅读对应文档。

## 使用

`make install` 会安装 CLI 和 shim，并在首次安装时生成注释形式的全局配置模板；再次安装不会覆盖已编辑的配置。用 `agentbox config path` 查看路径，编辑后运行 `agentbox config check`。`agentbox config show` 会显示生效配置及默认值或文件来源。

在工作目录执行 `agentbox manage .` 会登记 workspace 并生成 grant 模板。需要额外挂载或设备时，在首次运行前编辑输出的 grant 文件。已有容器的 grant 变更需运行 `agentbox recreate`。

managed 会话遇到配置错误会以状态码 95 退出，并提示 `agentbox config check` 或 `agentbox inspect`。未登记的目录仍运行宿主 CLI。用 `agentbox logs --last` 查看最近调用，`agentbox logs <exec-id>` 查看详情，`agentbox logs -f` 跟随 AionUI 等后台调用。
