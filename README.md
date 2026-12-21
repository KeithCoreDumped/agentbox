# Agentbox

> **Agentbox is a workspace-aware CLI-to-container runtime for coding agents.**

Install or update the prebuilt CLI (Linux / macOS, amd64 / arm64):

```sh
curl -fsSL https://github.com/KeithCoreDumped/agentbox/releases/latest/download/install.sh | sh
```

Behind a proxy, pass it to both curl and the script: `curl -fsSL -x http://127.0.0.1:7890 .../install.sh | sh -s -- --proxy http://127.0.0.1:7890`. Offline hosts: download `agentbox_<os>_<arch>.tar.gz`, `SHA256SUMS` and `install.sh` from a release into one directory and run `sh install.sh --archive agentbox_<os>_<arch>.tar.gz`. Version `vE.R.P` is bound to managed environment `eE-rR`; see [install.md](docs/user/install.md) (Chinese) for details. Agentbox is released under the [MIT License](LICENSE).

## 简介

Agentbox 让 Claude、Codex、Grok、Antigravity（`agy`）等 coding agent CLI 在按 workspace 隔离的 Docker 容器中运行。在宿主照常调用 `claude`、`codex`、`grok`、`agy`，已登记（managed）的 workspace 内的调用会被转到该 workspace 的容器中执行；未登记的目录仍运行宿主 CLI。每个 workspace 有独立的容器、CLI HOME（会话历史）与授权文件（grant）。

## 安装

```sh
curl -fsSL https://github.com/KeithCoreDumped/agentbox/releases/latest/download/install.sh | sh
```

安装脚本下载对应平台的压缩包，校验 SHA-256 后安装到 `~/.local/bin`，最后运行 `agentbox setup`。代理、离线安装、指定版本与版本号含义见 [安装](docs/user/install.md)。

## 快速上手

```sh
cd ~/project
agentbox manage .     # 登记 workspace，生成 grant 模板
agentbox pull         # 预先拉取镜像（推荐，避免 GUI 首个会话超时）
claude                # 在容器中运行
agentbox status       # 查看状态与下一步命令
```

容器在首次 claude/codex/grok/agy 调用或 `agentbox exec` 时创建。需要额外挂载、设备或 GPU 时，先 `agentbox grant edit .` 编辑 grant。

## 文档

| 文档 | 内容 |
|---|---|
| [安装](docs/user/install.md) | 代理、离线安装、`--version`、`--bin-dir`、版本号与环境 epoch/revision |
| [使用](docs/user/usage.md) | manage、grant、status、list、upgrade、reset、unmanage、export/import、uninstall、logs |
| [配置](docs/user/configuration.md) | config 命令、`[image]`、`[tools.mirrors]`、工具层、`agy`、statusline、MAC 地址与 hostname、workspace 网络代理、remote 访问 |
| [Python](docs/user/python.md) | uv/pip 镜像源、uv 共享缓存、宿主托管 Python、conda |
| [GPU](docs/user/gpu.md) | rootless Docker、NVIDIA GPU、CUDA Toolkit、`shm_size` |
| [故障排查](docs/user/troubleshooting.md) | doctor、logs、退出码、常见恢复 |
| [全新安装迁移](docs/user/migration/fresh-install.md) | 从不兼容的旧版本迁移 |
| [CHANGELOG](CHANGELOG.md) | 各版本的用户可见变化 |

问题与建议请在本仓库的 Issues 中提交。

开发与发布说明见 [贡献指南](CONTRIBUTING.md)。
