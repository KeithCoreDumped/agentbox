# Workspace 身份与路径

## 1. 路径一致

宿主与容器内 workspace 路径完全一致：

```text
Host:       /Users/alice/src/project
Container:  /Users/alice/src/project
```

不映射到 `/workspace`。Linux 中 `/Users/alice/...` 只是普通路径，同路径 bind mount 直接可用，容器内的父目录由 Docker 自动创建。路径一致避免 ACP cwd translation、diff/diagnostic path mismatch、resume mismatch 等一整类问题。容器内 HOME 字符串、grant 挂载与 CUDA Toolkit 挂载同样沿用宿主路径。

容器经环境变量与 `container.json` 获得明确的宿主平台 metadata，避免 agent 错误推断宿主 OS。

## 2. Canonicalization

workspace identity 基于 canonical path：

* 展开 `~`、相对路径、`.`/`..`、trailing slash；
* 经**文件系统**解析 symlink（realpath），不做纯词法处理；macOS 上 `/tmp` → `/private/tmp` 等按 realpath 结果；
* 大小写取目录项在磁盘上的真实大小写（macOS APFS 默认不区分大小写，`/Users/Alice` 与 `/Users/alice` 必须得到同一 canonical path）；不得无条件 lowercase，Linux 区分大小写；
* Unicode 归一化为 NFC 后再参与 hash；
* macOS 上路径须位于 Docker 可共享目录（`/Users`、`/Volumes`、`/private`、`/tmp`）。

mount source 与 target 都使用 canonical path。用户传入的路径经 symlink 解析后与 canonical 不同时，`manage` 提示实际使用的 canonical 路径。

登记约束：

* workspace root 不得等于宿主 HOME 或为其祖先（会与 HOME volume 同一挂载点或覆盖它），也不得覆盖该 workspace 的 CLI 状态路径（`~/.claude`、`~/.claude.json`、`~/.codex`、`~/.grok`、`~/.gemini/antigravity-cli`）及工具更新屏蔽目录；`manage` 拒绝，容器创建前再次检查，`doctor` 报告已登记 workspace 覆盖 HOME 的冲突。
* 登记 `~/.ssh`、`~/.config` 等 HOME 敏感目录（与 grant 拒绝源同一张表，见 [grant](grants.md#2-挂载规则)第 2 节）或其子路径时允许，但提示该目录对容器可写；`doctor` 同样告警。

## 3. Identity、容器名与 hostname

```text
workspace-id = hex(sha256("v1\0" + NFC(canonical-path) + "\0" + profile-name))
short-hash   = workspace-id[:12]
container    = <project>-<short-hash>
hostname     = managed-<label(project)>[-<label(profile)>]   profile ≠ default 时附加
```

`project` 取 canonical root 最后一级目录：lowercase，非 `[a-z0-9_.-]` 字符换为 `-`，去掉开头的 `_.-`（Docker 名称不能以标点开头），空串用 `ws`，限制 32 字符。容器名只为可读性，身份由 label 判定。一个 workspace 只有一个容器；替换过程中新容器临时名为 `<container>-new`，旧容器删除后改名。旧格式名 `<project>-managed-<short-hash>[-gN]` 的容器经 `agentbox upgrade` 迁移（[升级与迁移](upgrade-and-migration.md#9-旧版本状态迁移)第 9 节）。

hostname 只用于显示（statusline、shell prompt、`uname -n`），让宿主与容器共用的 statusline 配置能区分两边（接入方式见[用户配置](../user/configuration.md#statusline-显示-hostname)）。按 RFC 1123 单标签生成：`label` 把输入 lowercase，非 `[a-z0-9]` 字符换成 `-`，合并连续 `-`，去掉首尾 `-`，空串用 `ws`；整体截断到 63 字符并去掉尾部 `-`。

* 不含 `.`：`hostname -s` 与 bash `\h` 只显示第一段。
* 不带 short-hash：不同路径的同名目录可能得到相同 hostname，只影响显示。
* 不参与身份判定，不写 label，候选容器校验也不检查。实际值从 inspect 的 `Config.Hostname` 读取，与推导值不符时 `list` / `status --details` / `doctor` 标 `stale-hostname`；它不单独触发换容器，随下一次必要的换容器应用，也不进入会话提示。snapshot 镜像携带的旧 hostname 被显式 `--hostname` 覆盖。

## 4. Docker labels 是权威 metadata

容器 label 分为几组，常量定义在 `internal/container`：

* 身份：`agentbox.managed`、`agentbox.workspace`、`agentbox.workspace-id`、`agentbox.project`、`agentbox.profile`、`agentbox.created-by`；
* 版本：`agentbox.schema`、`agentbox.generation`、`agentbox.compat-epoch`、`agentbox.revision`、`agentbox.image`、`agentbox.image-digest`、helper 协议、工具层架构；
* 创建时固化的授权与宿主派生资源：`agentbox.grants-digest`、`agentbox.cuda`、`agentbox.uv`、`agentbox.uv-python`、`agentbox.conda`、网络与代理拓扑（[grant](grants.md#5-digest-与变更)、[GPU](gpu.md)、[网络代理](network-proxy.md)）；
* HOME 与运行目录：`agentbox.home-layout`、`agentbox.home-volume`、`agentbox.home-id`、`agentbox.run-serial`、`agentbox.run-layout`（[容器](container.md#3-运行目录-runagentbox)）。

宿主派生资源的 label 在每次 create 时显式写入，未使用时写空值，以覆盖 snapshot 镜像继承的旧值。

容器发现一律按 `label=agentbox.workspace-id=<id>` 过滤 `docker ps -a`，用户 `docker rename` 后仍能识别。所有 docker 输出按 JSON 解析，不解析人类可读格式。不维护 SQLite；Docker labels 加少量宿主状态（[宿主状态](host-state-and-logging.md#1-目录布局)）足够。

## 5. Profiles

只有 `default`。profile **名**参与 identity hash，同一路径在不同 profile 下有独立容器与 HOME。额外挂载与设备按 workspace grant 授予，不属于 profile。

## 6. Docker 后端

直接调用 `docker` CLI，不引入 Docker SDK。兼容 OrbStack、Docker Desktop、Linux Docker Engine（rootful 与本机自有 rootless，见[运行用户](container-user.md#2-daemon-模式检测)）。HOME 子路径挂载要求 Docker Engine ≥ 26.1；其他版本要求见镜像与各功能文档。
