# CHANGELOG

本文件按版本记录 Agentbox 的用户可见变化，最新版本在前。每个版本一节，标题为版本号；破坏性变更与需要执行的迁移步骤单独标出。版本号 `vE.R.P` 与 managed 环境的对应关系见 [安装](install.md#版本号与环境)。

记录从下列版本开始，此前的版本不再补记。

## v2.6.0

### 新增

* `agentbox pull`：不需要 managed workspace，拉取配置的 base 镜像、其环境 manifest，配置了 `[proxy]` 时还拉取代理镜像；进度写到 stderr，成功后在 stdout 列出已拉取的镜像。任一拉取失败时退出 1（即使本地已有该镜像）。不接受参数，不修改 workspace、grant 或容器。建议在首个 GUI 会话之前运行，避免首次创建容器时拉取镜像导致超时。
* 用户文档改为中文并拆分为安装、使用、配置、Python、GPU、故障排查与迁移说明，随每次发布同步到本仓库；新增 MIT 许可证（覆盖发布的二进制与文档）以及 bug 报告、功能建议的 issue 模板。

### 变更

* base 镜像不在本地时，`agentbox doctor` 与 `agentbox list` 的提示改为建议运行 `agentbox pull`。
* release notes 改为取自 CHANGELOG 中对应版本的一节。

### 迁移

无需额外操作。本版本只更新 CLI，环境与 v2.6.0-alpha.1 相同。旧文档中的 `agentbox image pull` 已不存在，改用 `agentbox pull`。
