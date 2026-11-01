# Agentbox 设计总览

> **Agentbox is a workspace-aware CLI-to-container runtime for coding agents.**

本目录是 Agentbox bootstrap 阶段的设计文档。文档只核验可实现性并固定关键决策,更底层的事项由实现者从文档推出。

| 文件 | 内容 |
|---|---|
| `00-overview.md` | 定位、边界、平台、架构、MVP 验收、开发顺序、已知限制 |
| `01-shim-and-routing.md` | shim 机制、host passthrough、递归护栏、routing 判定、版本探测 |
| `02-workspace-and-container.md` | workspace 规范化、容器身份、镜像、provisioning、文件系统、凭据、审批默认、profile |
| `03-session-execution.md` | docker exec 调用、env 转发、退出码、取消与 reaper、错误行为 |
| `04-host-state-and-logging.md` | host 侧状态布局、锁、执行日志与隐私 |
| `05-aionui-integration.md` | 对 AionUI/AionCore 的实测结论及其对设计的约束 |

---

## 1. 项目定位

Agentbox 是一个面向 coding agent 的轻量 workspace/container runtime。它运行在宿主机上,透明拦截 `claude`、`codex`、`grok` 等 CLI 调用,在需要时为当前 workspace 自动创建或复用隔离容器,并把真实 CLI 放进容器运行。

当前主要场景:

* macOS 宿主机,OrbStack 提供 Docker-compatible Linux 容器;
* AionUI 作为主要 GUI,也允许用户直接在终端运行 CLI;
* workspace 直接 bind mount 进容器,容器内路径与宿主完全一致;
* 只提供较轻的隔离:防止 agent 无意访问 workspace 之外的宿主文件、凭据和隐私数据;
* 不以防御恶意 container escape 为目标。

Agentbox **不是**新的 coding-agent GUI,也**不是** agent framework。

### MVP 覆盖的 CLI

* Claude Code
* Codex CLI
* Grok Build

AionUI 默认用自带 Node 的 `npx` 启动 Grok,PATH 上的 shim 拦不到;GUI 路径以 `command_override` 指向 `~/.local/lib/agentbox/bin/grok` 为正式用法。终端 `grok` 与 Claude / Codex 同形。

### 职责划分

AionUI 负责:conversation UI 与 history、diff/change review、model/mode controls、agent-specific UI、WebUI/remote access、对各 CLI 的已有集成。

Agentbox 负责:

* workspace → managed container 映射;
* managed container 的创建、启动、停止、检查;
* bind mount 与 runtime/profile 配置、per-workspace grant(额外挂载与设备);
* CLI invocation routing,host CLI 与 container CLI 的透明切换;
* 会话取消时容器内进程的清理;
* execution logging 与 container metadata;
* 少量管理命令。

Agentbox 当前不实现:GUI、conversation database、ACP/Claude/Codex 协议适配、terminal frontend、remote-session protocol、全局 daemon、HTTP API。

---

## 2. 实现语言与平台

使用 **Go**,单一静态 binary。

| Tier | 平台 |
|---|---|
| 1 | macOS arm64/amd64、Linux amd64/arm64 |
| 2 | Windows amd64/arm64 |

第一阶段只要求完整实现 macOS + Linux。平台相关代码集中在 `internal/platform/`,以 `platform_darwin.go` / `platform_linux.go` / `platform_windows.go` 区分。只有真正存在多平台实现的功能才需要抽象接口。

Windows 注意:普通用户无法创建 symlink,shim 应使用 `.exe` 副本或 launcher;进程替换不可用,使用 spawn + wait + exit-code forwarding。

---

## 3. 代码架构建议

```text
cmd/
    agentbox/           主 binary(同时作为 shim)
    agentbox-exec/      容器内 wrapper,静态 Linux binary,打进镜像

internal/
    cli/                agentbox 管理子命令
    shim/               argv[0] 角色判定、passthrough
    routing/            host / managed 判定
    workspace/          canonicalization、identity、manage 状态
    container/          docker CLI 封装、labels、provisioning、reaper
    homes/              共享 HOME volume、子路径身份、迁移与备份
    session/            docker exec 调用、env 转发、取消
    logging/
    config/
    metadata/
    platform/

image/
    Dockerfile          managed base image
```

不要为"架构漂亮"创建大量接口。

---

## 4. 开发原则

> Prefer transparent forwarding over protocol adaptation.
> Prefer Docker primitives over building a container runtime.
> Prefer AionUI capabilities over rebuilding GUI functionality.
> Prefer host/container path identity over path translation.
> Prefer Docker labels over maintaining duplicate container state.
> Prefer explicit workspace policy over guessing user intent.
> Prefer short-lived processes over a global daemon.
> Prefer simple local isolation over security architecture that damages normal development flexibility.
> Prefer failing loudly over silently falling back.

最后一条的含义:用户写下的配置无效时直接失败并说明原因,不回退到默认值、不跳过继续运行;配置有效但功能降级或容器落后于配置时,以提示告知用户(`03` 第 6 节),不静默吞掉。

新功能若明显扩大边界,先确认它究竟属于 Agentbox,还是应由 AionUI、Docker、coding CLI 或独立工具负责。

---

## 5. 安全模型

主要防止 coding agent **无意**:读取其他项目、读取 host credential、修改 workspace 之外文件、访问 host 私有数据。

不重点防御:恶意 Docker escape、kernel exploit、蓄意敌对的 agent、敌对镜像、容器内敌对 root 进程。

不为理论安全等级牺牲 bind mount、GPU、设备访问和正常开发体验。但坚持:

> 没有显式 grant 的 host path 不应自动进入 container。

grant 以 per-workspace 文件形式存放在宿主 `~/.config/agentbox/workspaces/`(`02` 第 15 节),不存在于项目目录,仓库内容无法给自己授予宿主访问。

容器内 `$HOME` 与宿主 HOME 使用相同路径,但内容来自共享 named volume `agentbox-homes-v1` 中按 workspace ID 隔离的子目录,不是宿主 HOME 的 bind mount,也不是按 profile 共享的整卷 HOME。只有 workspace 与显式 grant 的宿主路径会进入容器;位于 HOME 内的 workspace 或 grant 作为嵌套挂载出现(`02` 第 7 节)。

**容器内 root**:rootful Docker 下 agent 可经免密 `sudo` 获得容器内 root,用于安装工具链依赖等,默认开启、不提供开关。不把 sudo 限制为 `apt-get`/`dpkg`:apt hook、自制 deb 都能取得完整 root,这类限制只是假象。容器内 root 能触及的宿主资源仍只有 workspace、grant 挂载(`ro` 仍只读)、grant 设备与 `/run/agentbox`;不加 `--privileged`、不追加 capability,因此不能重新 mount 或访问其他设备。代价:

* Linux rootful Docker 下,容器内 root 写入 workspace 或 `rw` 挂载的文件在宿主上属于 root;
* 容器内 root 可无视宿主权限位读写上述已挂载路径中的文件;
* 容器内 root 可修改镜像内容(包括 `agentbox-exec`),影响持续到 recreate。这属于上文"不重点防御"的范围。

每个 managed workspace 有自己的容器 HOME(见 `02`),Claude / Codex / Grok 的会话历史与 CLI 状态互不共享。宿主 agent 配置只按 `config.toml` 白名单以环境变量、CLI 配置键、附属配置文件三类透传项目进入容器(`02` 第 8 节),不挂载宿主配置目录。审批起始默认由 Agentbox 写入各 CLI 配置(Claude bypass、Codex `approval_policy=never`、Grok `always-approve`),workspace 文件的 `permission` 可改为 `ask`;专用 CLI flag(如 `--permission-mode auto`)盖过该默认(`02` 第 8.6 节)。

---

## 6. MVP 用户体验

```bash
cd ~/src/demo-app
agentbox manage .
```

`manage` 只登记 workspace 并生成带说明的 grant 模板(`02` 第 15.1 节),不创建容器。需要额外挂载或设备时,用户在首次使用前编辑该文件;不需要时无须任何操作。容器在首次 managed 调用(或 `agentbox exec`)时按当时的 grant 创建。未 manage 的目录不受影响,始终运行宿主 CLI。

之后用户照常从 Finder 启动 AionUI,打开 `/Users/alice/src/demo-app`,选择 Claude、Codex 或(经 `command_override`)Grok。Agentbox 自动:

```text
cwd 命中 managed workspace
↓
ensure demo-app-managed-xxxxxxxxxxxx
↓
mount /Users/alice/src/demo-app 到同一路径
↓
start / reuse container
↓
在容器内运行真实 CLI,并保证会话取消时容器内进程被清理
```

AionUI 不需要知道 container、Docker、Agentbox 的存在。未 managed 的目录仍运行宿主原生 CLI。终端里的 `claude update` / `grok update` 继续正常更新宿主 CLI。

首次创建容器时若镜像不在本地会自动拉取,进度写到 stderr;GUI 会话看不到这些输出,可能因此超时。建议在终端完成首次创建:`manage` 询问 `Create the container now? [y/N]` 时回答 y,或运行:

```bash
agentbox exec . -- true       # 在终端创建容器并拉取镜像,避免首个会话超时
```

首次使用前还需在环境或配置中提供 API key(见 `02` 凭据一节)。Codex 默认沿用宿主 `codex login --with-api-key` 的登录与 endpoint;也可在调用环境中同时设置 `AGENTBOX_CODEX_BASE_URL` 与 `AGENTBOX_CODEX_API_KEY`,让 managed 会话使用独立凭据。Grok 与 Claude 相同,使用调用环境转发的 `XAI_API_KEY` 与可选 endpoint 变量(如 `GROK_XAI_API_BASE_URL`)。grok.com 浏览器登录在容器内不可用。

---

## 7. MVP 验收条件

### Host passthrough
* unmanaged context 下 `claude --version`、`codex --version`、`grok --version`、`claude update` 与真实宿主 CLI 行为一致,不陷入递归 shim。
* 宿主未安装某 CLI 时,shim 的表现与"命令不存在"一致(exit 127)。

### Workspace management
* `agentbox manage PATH` 后该 workspace 被识别为 managed;其子目录作为 cwd 时同样命中。

### Container creation
* 第一次 managed 调用自动创建 `<project>-managed-<hash>`,labels 正确;第二次复用。

### Path identity
* host 与 container 内 workspace 路径完全相同。

### Isolation
* 容器内 workspace 可见;`$HOME` 路径与宿主相同,内容来自 `agentbox-homes-v1` 中该 workspace 的子目录,其他未经授权的宿主目录与其他 workspace 的 CLI 历史不可见。

### Claude / Codex / Grok
* AionUI 对 Claude 与 Codex 的原生调用经 shim 进入容器;Grok 需把 `command_override` 指到 shim。Agentbox 不解析任何协议。
* 终端中在 managed workspace 内直接运行 `claude` / `codex` / `grok`,容器内 CLI 以正常交互界面运行(`03` 第 1.1 节)。

### Version probe
* `claude --version` / `codex --version` / `grok --version` 始终 host passthrough,返回宿主 CLI 版本,不查询 Docker;managed 会话使用同一宿主版本(统一工具层,`01` 第 8 节)。

### Concurrency
* 同一 workspace 同时启动两个 session 不会创建两个容器;两个 `docker exec` 可同时存在。

### Cancellation
* AionUI 取消会话(对 shim 进程组 SIGKILL)后,容器内对应 CLI 进程及其子进程在有限时间内被终止,不残留孤儿。

### Test/probe
* AionUI 的 CLI detection 不会为临时目录创建永久容器。

### Logging
* 每次 invocation 有 host 侧记录;默认不含 prompt、源码、stdout/stderr、secret。
* 失败的 invocation 可经 `agentbox logs <exec-id>` 查到原因与修复建议。

### 配置
* `config.toml` 或 grant 文件无效(语法错误、未知键、规则不满足)时 managed 调用直接失败,不回退默认值;未 manage 的目录不受影响。

---

## 8. 开发顺序

1. 单 binary、argv[0] shim、host CLI 解析、PATH sanitize、递归护栏、host passthrough、日志。先证明安装 Agentbox 后宿主 CLI 没有被破坏。
2. workspace canonicalization、manage/unmanage 状态、容器命名、Docker label discovery。
3. 镜像 Dockerfile、镜像自动拉取、lazy create/start、bind mount、docker exec、env 转发。
4. 版本探测规则。
5. 取消机制:容器内 wrapper、flock、reaper。
6. 分别验证 Claude、Codex、Grok。
7. 并发锁、`doctor` / `list` / `status --details`。

---

## 9. 第一阶段不实现

GUI、AionUI fork、ACP proxy、remote nodes、workspace sync、multi-host migration、filesystem filtering、FUSE、permission approval UI、image builder UI、通用 credential vault、OAuth 登录流程、profile DSL、grant 复用、GPU 调度与配额、glibc 兼容镜像、容器内安装内容的持久化、automatic image upgrade、idle GC、mobile client、Tailscale、Web API、Kubernetes、container snapshot migration。

---

## 10. 已知限制

Network proxy 和网关式 API key 代理见 [06-network-proxy.md](06-network-proxy.md);目前仅支持 Linux Engine/WSL2 mirrored,不提供通用 credential vault。

* **Grok Build / AionUI**:AionUI 默认经 bundled Node 执行 `npx`,PATH shim 拦不到;需把 Grok 的 `command_override` 指到 `~/.local/lib/agentbox/bin/grok`。grok.com 浏览器登录在容器内不可用,managed 会话需要调用环境提供 `XAI_API_KEY`。调用者的 `GROK_CONFIG` / `GROK_CONFIG_PATH` overlay 暂不支持;`grok agent serve` / `headless` / `leader` 与 `--leader` 暂不支持,Agentbox 不拦截,只记提示,由 grok 在容器内自然失败。
* **Claude 订阅额度**:容器内 Claude 只能通过 `ANTHROPIC_AUTH_TOKEN` 或 `ANTHROPIC_API_KEY` 走 API 计费,Pro/Max 订阅额度不可用。这同样适用于终端交互会话;`claude login` 命中 host 白名单,登录的是宿主而非容器。
* **会话 resume**:宿主与容器的 `$HOME` 路径相同、内容不同(容器使用 `agentbox-homes-v1` 中该 workspace 的子目录),同一 workspace 在 managed/unmanaged 之间切换后,`--resume` 找不到另一侧的会话。不同 managed workspace 也不再共享容器内会话。
* **HOME 卷 prune**:`agentbox unmanage` 默认保留对话历史(只在确认或 `--delete-home` 时删除),但最后一个引用 `agentbox-homes-v1` 的容器消失后,`docker volume prune --all` 会删掉整卷。备份用 `agentbox export` / `agentbox export --all`。
* **CLI 版本不做兼容保证**:容器内 CLI 与宿主同版本(统一工具层),宿主 CLI 过旧时容器内同样过旧;宿主没有或布局不受支持的 CLI 在容器内也不可用,由 doctor 报告。容器内更新被只读空挂载阻止,需在宿主更新。
* **首次 pull**:容器未创建、镜像不在本地时,首个会话可能超过 AionUI 的启动超时;先在终端用 `agentbox manage` 回答 y 或 `agentbox exec PATH -- true` 创建容器。
* **挂载宿主二进制**:镜像 glibc(trixie 2.41)低于宿主时,grant 挂载的宿主二进制可能无法运行;macOS 宿主的原生二进制无法在容器内运行(`02` 第 15.5 节)。
* **容器内安装随兼容升级保留**:经 `sudo` 安装的依赖在同一 epoch 的 `upgrade` 与 `grant apply` 后仍在;跨 epoch 的 `upgrade` 不保留旧可写层(经 y/N 确认),`reset` 丢弃可写层。修改 grant 挂载列表必须换容器,由 `grant apply` 完成(`02` 第 15.4 节)。
* **设备与 GPU 仅限 Linux**:macOS 上 Docker 运行在虚拟机内,宿主设备无法经 grant 传入。`gpu = true` 通过 NVIDIA Container Toolkit 共享全部 GPU,不提供独占、调度或配额,不代装 CUDA 用户态。rootless Docker 以容器 UID 0 映射当前宿主用户,仅支持本机自有 unix socket daemon;proxy 网络暂不支持 rootless。详见 `02` 第 6、15 节。
* **容器内嵌套沙箱**:不安装 bubblewrap / socat,不放宽 Docker 默认 seccomp / AppArmor。容器即隔离边界;CLI 内层沙箱(bwrap)不可用。Codex 配置桥写入 `sandbox_mode=danger-full-access`;调用者仍可用 `--sandbox` 改回 `workspace-write`,shell 命令会因 bwrap 失败。
* **审批起始默认**:Agentbox 写入各 CLI 配置,不插模式 flag。调用者自带 `--settings` 时 Claude 的 bypass 默认也不写入。管道/AionUI 下 `permission = "ask"` 的审批提示无人应答。
