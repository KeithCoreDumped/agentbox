# 安装

发布版 CLI 支持 Linux 与 macOS，amd64 与 arm64。安装或更新：

```sh
curl -fsSL https://github.com/KeithCoreDumped/agentbox/releases/latest/download/install.sh | sh
```

安装脚本下载 `agentbox_<os>_<arch>.tar.gz` 与同一版本的 `SHA256SUMS`，校验 SHA-256 后安装二进制，最后运行 `agentbox setup`。`setup` 在 shim 目录建立 `claude`、`codex`、`grok`、`agy` 等链接，并在首次安装时生成注释形式的全局配置模板；再次安装不会覆盖已编辑的配置。

## 选项

| 选项 | 环境变量 | 作用 |
|---|---|---|
| `--version vX.Y.Z` | `AGENTBOX_VERSION` | 安装指定版本，默认最新正式版 |
| `--proxy URL` | `AGENTBOX_PROXY` | 下载使用的代理，传给 `curl -x` |
| `--bin-dir DIR` | `AGENTBOX_BIN_DIR` | 安装目录，默认 `~/.local/bin` |
| `--archive FILE` | | 离线安装已下载的压缩包 |

通过管道运行时，选项写在 `sh -s --` 之后，例如：

```sh
curl -fsSL https://github.com/KeithCoreDumped/agentbox/releases/latest/download/install.sh | sh -s -- --version vX.Y.Z
```

## 代理

不带 `--proxy` 时，curl 使用 `https_proxy`、`all_proxy`、`no_proxy` 等环境变量。也可以显式指定，下载脚本本身与脚本内的下载都需要代理：

```sh
curl -fsSL -x http://127.0.0.1:7890 https://github.com/KeithCoreDumped/agentbox/releases/latest/download/install.sh | sh -s -- --proxy http://127.0.0.1:7890
```

## 离线安装

无法访问 GitHub 的主机，先在别处从同一个 release 下载 `agentbox_<os>_<arch>.tar.gz`、`SHA256SUMS` 和 `install.sh`，复制到同一目录后运行：

```sh
sh install.sh --archive agentbox_linux_amd64.tar.gz
```

`SHA256SUMS` 必须与压缩包位于同一目录。

## 版本号与环境

版本号 `vE.R.P` 对应 managed 环境 `eE-rR`，发布版 CLI 默认使用对应的 base 镜像 `agentbox-base:eE-rR`：

* **主版本 E**：compat epoch。升级到新主版本后，已有 workspace 需要运行 `agentbox upgrade --all`，经确认后以新镜像创建容器，不保留旧可写层（HOME 保留）。
* **次版本 R**：环境 revision。升级后运行 `agentbox upgrade`，同一 epoch 的组件迁移在原容器内完成。
* **修订号 P**：只更新 CLI。

建议升级 CLI 后先运行 `agentbox pull` 拉取新环境所需镜像，再按 `agentbox status` 或 `agentbox doctor` 的提示运行 `agentbox upgrade`。CLI 更新后不会自动迁移。`install.sh` 安装后会替换仍在运行的旧版 uv 硬链接代办（`uv = true` 的容器），并为运行中的容器重新登记；容器的 reaper 若仍是旧版，且该容器没有进行中的会话和 remote 连接，也会当场替换。有会话时保留旧 reaper 并提示一行，等到某次会话启动时没有其他会话、或会话全部结束后再替换；需要立即生效时运行 `agentbox stop` 后重新开始会话。

形如 `vE.R.P-alpha.N`、`-beta.N`、`-rc.N` 的版本是预发布版本，默认安装不会取到，需要用 `--version` 指定。

## 卸载

见 [使用](usage.md#卸载)。从不兼容的旧版本迁移见 [全新安装迁移](migration/fresh-install.md)。
