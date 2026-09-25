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

进行中的实施计划放在 `docs/plans/`,例如 [260926-workspace-grants.md](docs/plans/260926-workspace-grants.md)(workspace grants 与容器内 sudo)、[260925-agent-config-passthrough.md](docs/plans/260925-agent-config-passthrough.md)(Claude/Codex 配置与附属文件透传)。

实现者应先读 `00`,再按 `00` 第 8 节的开发顺序逐个模块阅读对应文档。
