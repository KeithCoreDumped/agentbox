# Agentbox 设计总览

> **Agentbox is a workspace-aware CLI-to-container runtime for coding agents.**

本目录描述 Agentbox 当前的内部机制、不变量与理由。命令、配置键与可观察行为等对外约定见 [用户文档](../../README.md#文档),设计文档只在需要时链接,不重复。

| 文件 | 内容 |
|---|---|
| [overview.md](overview.md) | 定位、边界、平台、代码结构、原则、安全模型、已知限制 |
| [shim-and-routing.md](shim-and-routing.md) | shim 机制、host passthrough、递归护栏、routing 判定、版本探测 |
| [workspace.md](workspace.md) | workspace 路径一致、canonicalization、identity、容器名与 hostname、labels |
| [container.md](container.md) | 容器创建参数、运行目录、HOME volume、可写层、provisioning 与生命周期 |
| [container-user.md](container-user.md) | 容器运行用户、passwd 与 ensure-user、sudo、rootless 适配与限制 |
| [grants.md](grants.md) | workspace grant 文件、挂载与设备规则、digest 与变更、doctor 检查 |
| [gpu.md](gpu.md) | GPU 透传、驱动变化恢复、共享内存、宿主 CUDA Toolkit |
| [session-execution.md](session-execution.md) | docker exec 调用、env 转发、loopback 代理隧道、退出码、取消与 reaper、错误与提示 |
| [host-state-and-logging.md](host-state-and-logging.md) | 宿主侧状态布局、登记、管理命令约束、执行日志与隐私 |
| [network-proxy.md](network-proxy.md) | `network = "proxy"` 的 sidecar 拓扑、策略、生命周期与凭据网关 |
| [agent-config.md](agent-config.md) | 各 CLI 的配置桥、凭据、附属文件、OAuth 透传与审批默认 |
| [image.md](image.md) | managed 镜像内容、固定入口、版本标识、构建、发布与拉取 |
| [tool-layer.md](tool-layer.md) | 统一工具层、包管理器配置、conda 与 uv 共享缓存 |
| [upgrade-and-migration.md](upgrade-and-migration.md) | 环境版本与兼容判定、维护命令、保留可写层的替换、跨 epoch 重放、旧状态迁移 |

---

## 1. 定位

Agentbox 运行在宿主机上,透明拦截 `claude`、`codex`、`grok`、`agy` 等 coding agent CLI 的调用:cwd 位于已登记(managed)workspace 内时,为该 workspace 创建或复用一个隔离容器,并在其中运行真实 CLI;其余调用原样交给宿主 CLI。

* 宿主为 macOS(OrbStack、Docker Desktop)或 Linux(rootful、rootless Docker Engine);
* workspace 直接 bind mount 进容器,容器内路径与宿主完全一致;
* 只提供较轻的隔离:防止 agent 无意访问 workspace 之外的宿主文件、凭据和隐私数据;不以防御恶意 container escape 为目标。

调用方不需要知道 Agentbox 的存在:用户在终端直接运行 CLI,GUI 或其他后台程序经 PATH 启动 CLI,都经同一个 shim。终端调用走交互终端模式,其余(管道、非 TTY)走管道模式,两者只在 TTY 分配与提示显示上不同([会话执行](session-execution.md#11-tty-分配)第 1.1、6 节)。调用方若不经 PATH 解析 CLI(例如用自带 Node 的 `npx` 启动),shim 拦不到;此时把调用方配置的 CLI 路径指向私有 shim 目录中的同名入口([shim 与 routing](shim-and-routing.md#1-安装布局)第 1 节)。

Agentbox **不是** coding-agent GUI,也**不是** agent framework。

### 职责

Agentbox 负责:

* workspace → 容器映射,容器的创建、启动、停止、替换与删除;
* bind mount、per-workspace grant(额外挂载、设备、GPU、网络模式、uv/conda 共享);
* CLI 调用 routing,宿主 CLI 与容器 CLI 的透明切换;
* 宿主 CLI 到容器的统一工具层,各 CLI 配置与凭据的白名单投影;
* 会话取消时容器内进程的清理;
* 执行日志、容器元数据与少量管理命令。

Agentbox 不实现:GUI、conversation database、ACP / Claude / Codex 协议适配、terminal frontend、remote-session protocol、全局 daemon、HTTP API、通用 credential vault。

### 典型流程

```text
agentbox manage .                     登记 workspace,生成 grant 模板,不创建容器
claude(cwd 位于 workspace 内)
↓ shim:cwd 命中 managed root
↓ ensure <project>-<id12>:首次调用时按当时的 grant 创建(镜像缺失时自动拉取)
↓ start / reuse,刷新工具层与投影配置
↓ docker exec 容器内 wrapper → 真实 CLI,cwd 与宿主一致
```

首次创建在 stderr 输出进度,GUI 类调用方看不到这些输出,可能在镜像拉取期间超时;用户文档建议先在终端运行 `agentbox pull` 或 `agentbox exec . -- true`。未 manage 的目录始终运行宿主 CLI,`claude update` 等宿主管理命令照常更新宿主 CLI。

---

## 2. 实现语言与平台

Go,单一静态 binary;容器内 wrapper `agentbox-exec` 是同仓库构建的静态 Linux binary,打进镜像。发布 macOS 与 Linux 的 amd64/arm64。

平台相关代码集中在 `internal/platform/`(`platform_darwin.go`、`platform_linux.go`、`platform_windows.go`)。Windows 只有接口桩:普通用户无法创建 symlink,shim 需改为 `.exe` 副本;进程替换不可用,需改为 spawn + wait + exit-code forwarding。只有真正存在多平台实现的功能才抽象接口。

---

## 3. 代码结构

```text
cmd/agentbox/           主 binary,同时作为 shim
cmd/agentbox-exec/      容器内 wrapper(会话、--kill、隧道、ensure-user、HOME 初始化、/tmp 转移、uv 启动器等 helper 模式)

internal/
    shim/ routing/      argv[0] 角色判定、host passthrough、routing、managed 会话编排与提示
    cli/                agentbox 管理子命令
    workspace/          canonicalization、identity、容器名与 hostname、登记表
    grants/             workspace 文件:grant 与会话列表、挂载与设备规则、digest
    config/ reserved/ confighint/   config.toml 加载与列表合并、保留键表、配置错误对应的检查命令
    container/          docker CLI 封装、provisioning、统一评估、替换与维护、reaper、proxy 组件与 keeper
    session/            docker exec、env 规则(envrules)、loopback 代理转发、凭据网关登记
    tunnel/             stdio 多路复用隧道
    proxy/              代理配置渲染与校验、网关登记与转发(不调用 docker)
    *bridge/            各 CLI 配置桥与 env 规则(claude、codex、grok、agy、oauth)
    auxfiles/ hostinput/  附属文件投递与 helper 协议、宿主输入读取层
    tools/ version/     统一工具层、宿主 CLI 版本解析
    homes/              共享 HOME volume 与子目录身份
    envstate/ envver/ release/ migrate/ replay/ flatten/   环境版本、发布 manifest、升级与可写层保存
    uvcache/ linkagent/ pkgcfg/ overlay/                   uv/pip/conda 共享与配置
    mountspec/ rundir/ metadata/ paths/ fslock/ atomicfile/ platform/ logging/ prompt/   挂载参数、run 目录访问、路径、锁、平台与交互等公共部分
    testutil/           测试辅助

image/                  managed base 镜像(Dockerfile、rootfs)
environment/            环境 epoch、tools.json、migrations、env manifest 镜像
scripts/                安装脚本与验证脚本
```

不为"架构漂亮"创建接口;docker 交互一律经 `docker` CLI。

---

## 4. 开发原则

> Prefer transparent forwarding over protocol adaptation.
> Prefer Docker primitives over building a container runtime.
> Prefer host/container path identity over path translation.
> Prefer Docker labels over maintaining duplicate container state.
> Prefer explicit workspace policy over guessing user intent.
> Prefer short-lived processes over a global daemon.
> Prefer simple local isolation over security architecture that damages normal development flexibility.
> Prefer failing loudly over silently falling back.

最后一条的含义:用户写下的配置无效时直接失败并说明原因,不回退到默认值、不跳过继续运行;配置有效但功能降级或容器落后于配置时,以提示告知用户([会话执行](session-execution.md#6-进度与提示notices)第 6 节),不静默吞掉。

新功能若明显扩大边界,先确认它属于 Agentbox,还是应由调用方、Docker、coding CLI 或独立工具负责。

---

## 5. 安全模型

主要防止 coding agent **无意**:读取其他项目、读取宿主凭据、修改 workspace 之外的文件、访问宿主私有数据。不重点防御:恶意 Docker escape、kernel exploit、蓄意敌对的 agent、敌对镜像、容器内敌对 root 进程。不为理论安全等级牺牲 bind mount、GPU、设备访问和正常开发体验,但坚持:

> 没有显式 grant 的宿主路径不应自动进入容器。

* grant 存放在宿主 `~/.config/agentbox/workspaces/`,不在项目目录中,仓库内容无法给自己授予宿主访问([grant](grants.md#1-文件位置与解析))。
* 容器内 `$HOME` 与宿主 HOME 路径相同,内容来自共享 named volume `agentbox-homes-v1` 中按 workspace 隔离的子目录,不是宿主 HOME 的 bind mount。只有 workspace 与 grant 的宿主路径进入容器;位于 HOME 内的以嵌套挂载出现。各 workspace 的 CLI 会话历史与状态互不共享。
* 宿主 agent 配置只按白名单以环境变量、CLI 配置键、附属配置文件三类投影进容器,不挂载宿主配置目录([agent 配置](agent-config.md#1-边界))。审批起始默认由 Agentbox 写入各 CLI 配置,workspace 文件的 `permission = "ask"` 可收回,调用者显式的 CLI flag 优先。
* 宿主读取会投影进容器的宿主输入时,解析一旦进入容器可写路径就不得逃出,最终目标须为普通文件;容器无法借符号链接、FIFO 或设备让宿主读到其他文件或阻塞([agent 配置](agent-config.md#2-宿主输入读取)第 2 节)。

**容器内 root**:agent 可经免密 `sudo` 获得容器内 root,用于安装依赖等,默认开启、不提供开关(sudoers、`--cap-drop MKNOD` 与 rootless 下的差异见[运行用户](container-user.md#4-容器内-root-与-sudo)第 4 节)。不把 sudo 限制为 `apt-get`/`dpkg`:apt hook、自制 deb 都能取得完整 root,这类限制只是假象。容器不加 `--privileged`、不追加 capability,并去掉 `CAP_MKNOD`,因此容器内 root 不能重新 mount、访问未授权设备或在 bind 挂载中创建设备节点;它能触及的宿主资源仍只有 workspace、grant 挂载(`ro` 仍只读)、grant 设备与 run 目录的容器可写部分。代价:

* Linux rootful Docker 下,容器内 root 写入 workspace 或 `rw` 挂载的文件在宿主上属于 root;
* 容器内 root 可无视宿主权限位读写已挂载路径中的文件;
* 容器内 root 可修改镜像内容(包括 `agentbox-exec`),影响持续到容器被替换。这属于"不重点防御"的范围。

---

## 6. 已知限制

* **调用方拦截**:不经 PATH 解析 CLI 的调用方需要把 CLI 路径指向 shim(第 1 节)。
* **登录与凭据**:容器内不支持浏览器登录;`claude login`、`codex login` 等命中宿主命令白名单,登录的是宿主。容器内 CLI 的凭据来自调用环境转发的变量、宿主 Codex 登录状态或 `agy` 的宿主 OAuth 透传([agent 配置](agent-config.md))。
* **Grok**:调用者的 `GROK_CONFIG` / `GROK_CONFIG_PATH` overlay 不转发;`grok agent serve` / `headless` / `leader` 与 `--leader` 不拦截,只记提示,由 grok 在容器内自然失败。
* **会话 resume**:宿主与容器的 `$HOME` 路径相同、内容不同,同一 workspace 在 managed/unmanaged 之间切换后 `--resume` 找不到另一侧的会话;不同 managed workspace 也不共享会话。
* **HOME 卷 prune**:最后一个引用 `agentbox-homes-v1` 的容器消失后,`docker volume prune --all` 会删除整卷;备份用 `agentbox export`。
* **CLI 版本**:容器内 CLI 与宿主同版本(统一工具层);宿主没有或安装布局不受支持的 CLI 在容器内也不可用,由 doctor 报告。容器内更新被只读空挂载阻止,需在宿主更新。
* **挂载宿主二进制**:镜像基于 Debian trixie(glibc 2.41),宿主 glibc 更新时 grant 挂载的宿主二进制可能无法运行;macOS 宿主的原生二进制无法在容器内运行。
* **可写层**:经 `sudo` 安装的内容在 `grant apply` 与同 epoch `upgrade` 后保留;跨 epoch `upgrade` 以新镜像建容器,只尽力重放可识别的系统级改动;`reset` 丢弃可写层。修改挂载列表必须换容器。
* **设备与 GPU 仅限 Linux**:macOS 上 Docker 运行在虚拟机内,宿主设备无法经 grant 传入。`gpu = true` 经 NVIDIA Container Toolkit 共享全部 GPU,不提供独占、调度或配额。
* **网络代理**:`network = "proxy"` 只支持 Linux rootful Docker Engine(含 WSL2 mirrored);默认网络的 loopback 代理转发在所有平台可用([会话执行](session-execution.md#22-宿主-loopback-代理转发)第 2.2 节、[网络代理](network-proxy.md#1-定位与平台))。
* **容器内嵌套沙箱**:不安装 bubblewrap / socat,不放宽 Docker 默认 seccomp / AppArmor。容器即隔离边界,CLI 内层沙箱(bwrap)不可用;Codex 配置桥写入 `sandbox_mode=danger-full-access`,调用者改回 `workspace-write` 时 shell 命令会因 bwrap 失败。
* **审批**:managed 会话默认无审批运行;`permission = "ask"` 仅作兜底,只恢复各 CLI 自身的审批行为,Agentbox 不为管道调用方代答审批提示。
