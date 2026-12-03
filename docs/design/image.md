# Managed 镜像

所有 workspace 共用一个 base 镜像 `agentbox-base`。镜像只提供运行环境与容器内 helper；agent CLI 与日常工具由宿主工具层提供（[工具层](tool-layer.md)），环境 revision 的迁移与跨 epoch 升级见[升级与迁移](upgrade-and-migration.md)。

## 1. 内容

* 基础镜像为 Debian trixie 的 `node:22-trixie-slim`：Node 22、glibc 2.41。另装系统 Python（含 `python3-dev`、pip、venv、`python-is-python3`）、`build-essential` 与 `pkg-config`、常用命令行工具（网络与数据、搜索、压缩、进程排查、git/git-lfs、编辑器），以及 tini、sudo。清单以 `image/Dockerfile` 为准。
* 预装编译工具链是为了 node-gyp 与 pip 原生扩展；Go、Rust、Java 等重型工具链不预装，由 agent 经 `sudo apt-get install` 补齐或经 grant 只读挂载。
* 系统 pip 遵循 PEP 668，不设 `PIP_BREAK_SYSTEM_PACKAGES`；依赖安装走 venv 或 uv。
* `fd` 为指向 `fdfind` 的软链接；`LANG=C.UTF-8`，不装 `locales`。
* 不包含 claude、codex、grok、agy、ccstatusline、uv/uvx、gh 及任何 CLI shim（[shim 与 routing](shim-and-routing.md#4-递归护栏)第 4 节）。镜像冻结的版本会与宿主分叉，且更新只能换容器。
* 不安装 bubblewrap 与 socat。Docker 默认 seccomp 禁止无 `CAP_SYS_ADMIN` 的进程创建 user namespace，装了也无法运行，反而误导以 `command -v bwrap` 探测沙箱的工具；容器内不支持嵌套沙箱（[总览](overview.md#6-已知限制)第 6 节）。
* 删除继承的 `node` 用户、组与 `/home/node`，不设 `USER`、`HOME`：uid/gid 1000 留给按宿主用户补齐的 passwd 条目（[运行用户](container-user.md#1-镜像与容器用户)第 1 节）。`/etc/sudoers.d/agentbox` 为无条件免密 sudo。
* glibc 2.41 是宿主二进制兼容性判断（[grant](grants.md#6-宿主二进制兼容性)第 6 节）与工具层 glibc 诊断的基准（`tools.ImageGLIBC`），更换发行版时一并更新。

## 2. 固定入口

宿主内容随时变化，镜像只放不变的入口，指向宿主每次刷新的 run 目录只读部分（[容器](container.md#3-运行目录-runagentbox)第 3 节）：

* `ENV PATH` 以 `/run/agentbox/ro/tools/bin` 开头；容器创建时也显式设置同一 PATH（GPU 容器追加 CUDA 路径）。
* `/etc/uv/uv.toml` → `/run/agentbox/ro/config/uv.toml`，`/etc/pip.conf` → `/run/agentbox/ro/config/pip.conf`。生成文件缺失时（macOS、宿主无配置）软链接悬空，uv 与 pip 视为没有系统级配置。
* `image/rootfs/` 复制到镜像根目录：
  * `/etc/profile.d/agentbox.sh`：`/etc/profile` 会为登录 shell 重设 PATH，脚本把工具层目录加回开头（已存在时不重复）；`/usr/local/cuda/bin` 存在时追加到末尾，`CUDA_HOME` 未设置时设为 `/usr/local/cuda`。
  * `/etc/ld.so.conf.d/zz-agentbox-cuda.conf`：GPU workspace 挂载的宿主 CUDA Toolkit 库路径（[GPU](../user/gpu.md)）。
* 不在 `/usr/local/bin` 等标准目录发布工具入口，也不改动 HOME 下的 shell 配置。

doctor 对运行中的容器检查这些文件（profile 脚本总是检查，GPU 或 CUDA 容器另查链接器配置）；旧镜像创建、缺少文件的容器由 `agentbox upgrade` 从当前镜像复制进去（[升级与迁移](upgrade-and-migration.md#6-同-epoch-原地迁移)第 6 节）。

## 3. 版本标识

| 标识 | 来源 |
|---|---|
| label `io.agentbox.helper-protocol` | 构建时 `go run ./internal/auxfiles/protocol` 的输出，与镜像内 `agentbox-exec --aux-protocol` 一致 |
| label `org.opencontainers.image.revision` | 源码 commit |
| label `io.agentbox.compat-epoch` | `environment/epoch` |
| label `io.agentbox.revision` | 只由 GHCR 发布流程分配；本地构建为空，显示 `unversioned` |

镜像另带 `/usr/share/agentbox/epoch`、`migrations/` 与 `baseline.json`。baseline 记录 dpkg 包、apt manual 标记、全局 npm 与系统 pip 包，以及 `/etc`、`/usr/local`、`/opt` 下每个文件的哈希，供跨 epoch 重放比较容器改动（[升级与迁移](upgrade-and-migration.md#8-跨-epoch新系统环境与重放)第 8 节）；它必须是 Dockerfile 中最后一个文件系统步骤，才能覆盖整个镜像。

## 4. 构建

* `make image` 为 `EXEC_GOARCH`（默认 arm64）静态交叉编译 `agentbox-exec`，以 `--platform linux/<arch>` 构建并传入 helper 协议、commit 与 epoch，默认 tag 为 `:dev`。
* `DEBIAN_MIRROR=<主机名>` 在构建时替换 `deb.debian.org` 并保留在镜像 apt 源中，容器内 `sudo apt-get install` 同样使用；为空时保持官方源，CI 不设置。
* Dockerfile 不写 `# syntax=` 指令：该指令要求 BuildKit 从 Docker Hub 拉取 frontend 镜像，不可达时构建失败；Docker 23 起内置的 frontend 已支持 `COPY --link`。
* `agentbox-exec` 按 `TARGETARCH` 选择 `bin/agentbox-exec-<arch>`，以 `COPY --link` 成为独立层：前序层变化不使其重建，helper 变化也只产生这一层（约 5 MB）。CI 的 `go build` 写入 VCS 信息，每次构建都会产生新的 helper 层，其余层由缓存复用。

## 5. 发布

`.github/workflows/image.yml` 在 main 上相关路径变化（`image/`、`environment/`、helper 与 CI 生成工具的 Go 依赖集）或手动触发时运行，同一 ref 的运行串行，避免旧运行晚于新运行改写 `:dev`。

1. **resolve**：`gentools -verify` 重新下载 `environment/tools.json` 中的日常工具产物并校验 SHA-256；读取 `agentbox-env:e<E>` 的 revision 加 1 作为新 revision，`agentbox-base:eE-rR` 已存在时失败，revision 不复用。
2. **build**：amd64 与 arm64 各在原生 runner 上构建（不用 QEMU），按 digest 推送单架构镜像；层以 zstd 压缩、OCI media type 发布，GHA 缓存按架构分 scope。推送后拉取校验 helper 协议 label 与镜像内报告一致、baseline 存在。
3. **merge**：合并为多架构 index，打不可变 tag `eE-rR`。
4. **publish-env**：`genmanifest` 生成环境 manifest（epoch、revision、两架构镜像 digest、日常工具固定表、migration 链与 checksums；不含 CLI 组件），校验链从上一 revision 连续到目标，以 `FROM scratch` 镜像发布为 `agentbox-env:eE-rR`，并移动 `eE`（main 上另移动 `dev`、`latest`）。base 的 `dev` 等入口 tag 指向不可变 tag。已存在的 manifest tag 不覆盖。

约束：

* 拉取 zstd 层要求 Docker ≥ 23 或 containerd ≥ 1.5。
* GHCR 包须公开，新机器无需凭据即可拉取。
* CLI 发布不构建、不重打镜像。发布版 CLI 经 ldflags 把默认镜像固定为 `agentbox-base:eE-rR`，源码构建默认 `:dev`（[安装](../user/install.md)）。
* 镜像与宿主同架构，多架构 index 由 Docker 按平台选取；Linux 宿主与镜像架构不一致时创建容器报错，不做跨架构模拟。容器的工具架构记录在 label `agentbox.tool-arch`。

## 6. 拉取

* 创建容器时镜像不在本地即 `docker pull`，进度写到 stderr。
* `agentbox pull` 不需要 workspace，不读写状态、不加锁：拉取配置的 base 镜像；versioned 镜像再拉取并缓存其环境 manifest（unversioned 镜像没有环境镜像，只提示）；配置了 `[proxy]` 时拉取 sidecar 镜像。任一拉取失败即退出 1，即使本地已有该镜像。
* `agentbox upgrade` 自动拉取所需镜像与 manifest。
* 安装脚本与 `setup` 不拉取镜像：镜像体积大，且会破坏离线安装。

用户命令见 [使用](../user/usage.md)。
