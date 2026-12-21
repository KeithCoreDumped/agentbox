# CHANGELOG

本文件按版本记录 Agentbox 的用户可见变化，最新版本在前。每个版本一节，标题为版本号；破坏性变更与需要执行的迁移步骤单独标出。版本号 `vE.R.P` 与 managed 环境的对应关系见 [安装](docs/user/install.md#版本号与环境)。

记录从下列版本开始，此前的版本不再补记。

## v2.18.0-alpha.2

### 修复

* macOS 上经 `claude`、`codex` 等 shim 启动 managed 会话时，后台 reaper 被当作一次新的 CLI 会话启动而未运行，会话报 `proxy tunnel unavailable: proxy reaper unavailable` 失败。原因是 agentbox 重新执行自身时使用了 shim 链接的路径，按程序名被识别为 CLI。现在 reaper、proxy keeper、`ssh-proxy` 与 askpass 一律以解析后的 agentbox 二进制路径启动。Linux 不受影响。只需升级 CLI，不需要 `agentbox upgrade`。

## v2.18.0-alpha.1

### 破坏性变更

* SSH 桥改名为 remote，不保留兼容：grant 中的 `[[ssh]]` 改为 `[[remote]]`，键 `workspace` 改为 `target`；命令 `agentbox ssh check|sessions|disconnect` 改为 `agentbox remote check|sessions|disconnect`。仍含 `[[ssh]]` 的 grant 报配置错误（退出码 95），提示改名。迁移：`agentbox grant edit` 把 `[[ssh]]` 改为 `[[remote]]`、`workspace` 改为 `target`。原 `workspace` 的 ID 前缀写法不再接受，`target` 须写 workspace 路径、`agentbox list` 显示的 12 位 ID 或完整 ID。
* helper 协议升为 10。作为 remote 目标的 workspace（本机或远端）需要协议 10，旧容器报 `too old for the ssh bridge`。迁移：在作为目标的各 workspace 运行 `agentbox upgrade`；只发起连接的一侧仍只需协议 9。
* 移除容器内的 SSH 服务端（`agentbox-exec --sshd-stdio`）、agent 转发（`-A`）与 X11 转发。SSH 服务改由目标所在宿主的 `ssh-proxy` 提供，经 `docker exec` 进入目标容器。
* 会话中的程序被信号 N 杀死时，`ssh` 的退出码为 128+N，不再收到 exit-signal；远端主机 shell 目标下为 255，与连接错误无法区分。

### 新增

* `[[remote]]` 可访问三类目标：本机或远端的 agentbox workspace、本机或远端的任意 Docker 容器（新键 `user` 指定容器内用户），以及远端主机 shell（有 `host`、省略 `target`）。省略 `host` 表示本机，本机目标不经过 ssh。`target` 依次解析为 workspace 路径、workspace ID、容器名或至少 12 位的容器 ID。见[配置](docs/user/configuration.md#remote-访问)。
* `host` 支持 `user@host[:port]` 与 IPv6 写法，由 agentbox 拆分后交给 ssh。
* 认证：新键 `password`（明文，宿主 OpenSSH 8.4 或更新）与 `identity`（私钥路径），二者互斥。agentbox 自动建立并复用到每个主机的 ssh 主连接，在自己的 known_hosts（`~/.local/state/agentbox/ssh/known_hosts`）中首次连接自动接受 host key，key 变化时拒绝并给出删除旧条目的命令。不再要求宿主预先免交互登录并接受 host key（不写 `password`、`identity` 的条目仍须能免交互登录）。`grant show` 隐藏密码。
* 非 workspace 容器的端口转发：`--network host` 时宿主直接拨号或监听，其他情况按需启动中继（Linux rootless Docker 上经 `nsenter`，否则为共享目标网络的 helper 容器），目标重启后自动重建。`agentbox doctor` 报告无主的 helper 容器。
* `agentbox remote check` 新增 `--all-workspaces`、`-v`，可一次检查多个条目，按条目列出通路、结果、能力（shell、sftp、转发方式）与警告；对特权容器、挂载 Docker socket 或宿主目录的容器以及主机 shell 给出警告。`agentbox remote sessions` 同时列出 ssh 主连接。
* `agentbox doctor` 在 workspace 根目录或 grant 挂载覆盖 grant 目录、且有 `[[remote]]` 密码时警告容器能读到密码。

### 变更

* remote 流量不经过 `network = "proxy"` 的规则，本机目标同样如此。

### 修复

* 经 remote 连接 workspace 时，`ssh-proxy` 在握手前联网刷新宿主工具，下载缓慢时超过 2 分钟的握手时限，连接失败。现在只用宿主已缓存的工具。
* 握手超时报 `did not answer the bridge handshake (not installed, a different version, or failed)`，误导为版本问题。现在报目标可能仍在启动（创建或唤醒容器），提示等待后重试；本机目标的 ssh-proxy 失败不再提示安装 agentbox。见[故障排查](docs/user/troubleshooting.md)。

## v2.14.0-alpha.3

### 修复

* 宿主 agy-powerline 升级到 3.x 后，managed `agy` 会话不显示状态栏，`agentbox doctor` 报 `statusLine dropped: command uses a host path`。agy-powerline 3.x 在 macOS 与 Linux 上把 `statusLine.command` 改为启动脚本 `'~/.agy-powerline/statusline.sh'`，Agentbox 现在也识别这种形式，改用容器内的 Node 运行 `statusline.js`，命令后的渲染参数（如 `--theme`）保留。只需升级 CLI，不需要 `agentbox upgrade`。见[配置](docs/user/configuration.md)。

## v2.14.0-alpha.2

### 新增

* grant 顶层键 `mac_address` 与 `hostname`，供绑定机器的 license 使用：容器以指定的 MAC 地址与 hostname 创建，`grant apply`、`upgrade`、`reset` 后保持不变。只改 `mac_address` 时，`grant apply` 原地重连网络，不换容器；Docker 无法设置 MAC 时退回为替换容器。`list` 与 `status` 显示 `stale-mac`、`network-detached`，多个 workspace 声明同一 MAC 时 `doctor` 报 `fail`。原地重连要求 Docker endpoint 是本地 unix socket，且守护进程 API 不低于 1.54。见[配置](docs/user/configuration.md#机器绑定的-licensemac-地址与-hostname)。
* [用 agent 配置用户态 CDI](docs/user/gpu-cdi-agent-prompt.md)：一段可直接交给 agent 的提示，由 agent 在无 root 的情况下生成 NVIDIA CDI spec 并设置 `[gpu] inject = "cdi"`。

### 变更

* `grant apply` 等保留可写层的替换更快：保存的改动直接作为一层叠在基础镜像上，新容器立即从中创建；保存层超过 4 层时才合并为 1 层。容器自创建以来除 `/tmp` 外没有改动时跳过保存（输出 `skipping docker commit`）。搬运 `/tmp` 期间新写入的条目不会被旧副本覆盖。`status --details` 的 `Saved changes` 显示保存层数与总大小。见[使用](docs/user/usage.md#grant)。
* `agentbox doctor` 的结果分为 `fail`、`warn`、`info`、`ok` 四级，只有 `fail`（已阻断使用、不会自行恢复）时退出码为 1。容器已停止、隧道未运行、link agent 未登记等下一次会话会自动修复的状态降为 `info`。见[故障排查](docs/user/troubleshooting.md#先看什么)。
* 安装新版本后，安装脚本立即替换仍在运行旧版本的 link agent，并重新登记使用 uv 共享缓存的运行中容器；空闲（没有会话和桥连接）的旧版本容器 reaper 也会被替换，忙碌的保留并给出一行提示。此前旧 reaper 要等容器停止后才会更新，SSH 桥等新功能在此之前不可用。
* `agentbox ssh check` 在远端做与真实连接相同的完整 grant 校验，`uv`、`conda`、`gpu` 的宿主前提不满足时在 check 阶段就报错。

### 修复

* 远端 grant 设置 `uv = true` 且 uv 只在登录 shell 的 `PATH` 中（如 `~/.local/bin`）时，SSH 桥连接报 `uv = true requires uv on the host PATH`。远端 ssh-proxy 由 sshd 以非登录 shell 启动，现在会读取远端登录 shell 的 `PATH` 并排在前面，查找宿主工具时与远端终端会话一致。远端须升级到本版本。见 [SSH 桥](docs/user/configuration.md#remote-访问)。
* containerd image store 下，替换容器后更早的快照镜像不会被删除，占用的磁盘空间持续增长。
* shim 目录以带引号的 `~/...` 写入 `PATH` 时不会展开，shim 不生效；`doctor` 现在报 `fail`，并给出改用 `$HOME` 或去掉引号的修法。

## v2.14.0-alpha.1

### 破坏性变更

* helper 协议升为 9，环境镜像同时更新。升级 CLI 后，旧容器不再转发宿主 loopback 代理（显示 `dropped-proxy` 与升级提示），也不能使用 SSH 桥：旧 helper 会把新隧道的 2 MiB 突发判为窗口溢出。迁移：在各 workspace 运行 `agentbox upgrade`。

### 新增

* SSH 桥：在 workspace grant 中添加 `[[ssh]]`（`name`、`host`、`workspace`，可选 `agentbox`），容器内的 agent 即可用原生 `ssh`、`scp`、`sftp`、`rsync`、`git` 及 `-L`/`-R`/`-A` 进入另一台主机上的 agentbox workspace 容器。连接由宿主 ssh 发出，宿主 SSH 身份不进入容器，只能到达远端 workspace 容器而非远端宿主 shell；远端容器停止时自动启动，需要升级或正在维护时拒绝。`[[ssh]]` 每次连接时重新读取，无需 `grant apply`。远端须安装 v2.14.0-alpha.1 或更高版本的 agentbox，本机须能免交互 ssh 登录远端并已接受其 host key。桥流量不经过 `network = "proxy"` 的规则。配置与安全说明见 [SSH 桥](docs/user/configuration.md#remote-访问)。
* `agentbox ssh check NAME [PATH]` 端到端探测远端 agentbox 与 workspace；`agentbox ssh sessions` 列出出站与入站桥会话；`agentbox ssh disconnect NAME|ID|--all` 断开会话并列出被保留的脱离进程。`agentbox doctor` 报告桥状态。

### 变更

* stdio 隧道每流窗口由 256 KiB 增至 2 MiB，经宿主 loopback 代理的下载（宿主→容器）单流吞吐明显提升；每容器并发连接上限由 1024 降为 128。
* 隧道进程在容器内以 root 运行，以便写入 `/etc/ssh/ssh_config.d/agentbox.conf`。
* 含 `[[ssh]]` 的 workspace 在容器运行期间常驻宿主 reaper 与隧道进程。

## v2.11.3-alpha.3

### 破坏性变更

* GPU 注入方式从 workspace grant 移到全局 `config.toml`：grant 的 `gpu` 恢复为只接受布尔值，v2.11.3-alpha.2 中的 `gpu = "cdi"` / `gpu = "toolkit"` 会报配置错误（退出码 95）。迁移：grant 改为 `gpu = true`，需要 CDI 时在全局配置（`agentbox config edit`）中加入 `[gpu]` 段并设置 `inject = "cdi"`，再在各 GPU workspace 运行 `agentbox grant apply`。用 alpha.2 以 `"cdi"` 创建的容器会提示一次 `grant apply`。

### 新增

* 全局配置 `[gpu] inject` 选择本机 GPU workspace 的注入方式：`"toolkit"`（默认，可不写，`--gpus all`）或 `"cdi"`（`--device nvidia.com/gpu=all`）。未写该键的已有配置与容器行为不变。修改后已有 GPU 容器保持原注入方式，`status`、`doctor` 与 `config edit` 提示在各 workspace `grant apply`。配置方法见 [GPU 文档](docs/user/gpu.md#注入方式全局配置-gpu-inject)。写入 `[gpu]` 后若退回更早的 CLI，会因未知配置键报错。

## v2.11.3-alpha.2

### 新增

* grant 顶层 `gpu` 新增 `"cdi"`：容器以 `--device nvidia.com/gpu=all` 经 Docker CDI 获得全部 NVIDIA GPU，不需要以 root 安装 NVIDIA Container Toolkit，适合共享服务器上的 rootless Docker。CDI spec 由用户用 `nvidia-ctk cdi generate` 生成到 daemon 的 CDI 目录（如 `~/.config/cdi`），驱动升级后须重新生成；Agentbox 不生成 spec。创建、启动和驱动变化重启前，Agentbox 检查 daemon 是否启用 CDI、能否识别 `nvidia.com/gpu=all`、spec 是否匹配当前驱动，不满足时报错并给出生成命令；spec 过期时不重启仍在运行的容器。配置方法见 [GPU 文档](docs/user/gpu.md#用户态-cdi)。
* `gpu = "toolkit"` 与 `gpu = true` 等价，行为不变，已有容器无需换容器。在 `true` 与 `"cdi"` 之间切换需运行 `agentbox grant apply`。

### 变更

* `gpu = true` 而 Docker daemon 缺少 NVIDIA Container Toolkit 时，容器启动失败的报错会提示安装 Toolkit 或改用 `gpu = "cdi"`；宿主找不到 Toolkit hook 时 `agentbox doctor` 也会警告。

## v2.11.3-alpha.1

### 修复

* 宿主 `agy` 1.5.30 起使用 unified 登录后，凭证改存为 `~/.gemini/antigravity-cli/antigravity-oauth-token-unified`（Keychain / Secret Service 账户 `antigravity-unified`），Agentbox 仍读取旧路径，managed `agy` 会话因此找不到宿主凭证。现在 Agentbox 按宿主是否存在 `antigravity-oauth-token-unified-session` 判断登录方式，读取对应凭证，并在容器内放置同名凭证与会话标记，不注入额外环境变量；两种登录方式之间不互相回退。容器内 `agy` 需为 1.5.30 或更高版本，`agentbox doctor` 显示检测到的登录方式，并在容器内版本过旧时警告。宿主的 `AGY_UNIFIED_LOGIN` 不再转发进容器。只需更新 Agentbox CLI，无需重建容器。
* WSL2 宿主上的 `reg.exe` 替身此前只在新建或替换容器时安装。现在会话启动已停止的容器、GPU 驱动恢复后，以及保留运行中容器的升级之后也会安装；非 WSL2 宿主不再执行这一步。

## v2.11.2

### 修复

* WSL2 宿主上，`CLAUDE_CODE_EVEN_MORE_DANGEROUSLY_SKIP_PERMISSIONS` 在容器内不生效，Claude 启动时提示 `has no effect while the Windows registry cannot be read for managed settings`，bypass 模式下删除关键路径仍会确认。容器与宿主共用 WSL2 内核，Claude Code 因此按 WSL 处理，去读 Windows 注册表中的托管策略，而容器里没有 `reg.exe`。现在新建或替换容器时，若内核为 WSL2，Agentbox 在容器内放一个 `/mnt/c/Windows/System32/reg.exe` 替身，对 Claude 的策略查询回答"未设置"，容器内不读取 Windows 托管策略。其他平台不创建该文件。已有容器在 `agentbox reset` 或其他替换容器的操作后生效。

## v2.11.1

### 破坏性变更

* 宿主的 `AIONUI_*` 环境变量不再默认转发。需要继续转发时，在 `[session]` 下的 `env` 列表中加入 `"AIONUI_*"`，例如 `env = ["AIONUI_*"]`。

### 变更

* 发布与安装地址迁到 `KeithCoreDumped/agentbox`，`agentbox-releases` 不再更新。已安装的 CLI 用新地址的 `install.sh` 重新安装即可更新，安装命令见仓库 README。

## v2.11.1-alpha.1

### 变更

* `permission = "full"`（默认）的 Claude 会话设置 `CLAUDE_CODE_EVEN_MORE_DANGEROUSLY_SKIP_PERMISSIONS=1`，bypass 模式下 Bash `rm` / `rmdir` 删除关键路径不再弹确认。此前无人值守会话中 subagent 执行这类删除会一直等待审批。需要 Claude Code 2.1.311 或更高版本；宿主已设置该变量时沿用宿主值（设为空值即关闭），`ask` 模式不设置。存在作用于 Bash 的 ask/deny 规则或 `PermissionRequest` hook 时该变量不生效。

## v2.11.0-alpha.1

### 破坏性变更

* 移除 `[session.env_passthrough]`，旧段会导致配置校验失败（退出码 95）。删除该段，在 `[session]` 中用 `env = ["GITHUB_TOKEN", "HF_*", "!HTTP_PROXY"]` 表示自定义差异。常用变量的内置转发规则继续生效。
* 投影键和宿主命令的列表改为在默认值上追加。此前依赖整体替换来移除的默认项，现在须显式写成 `!条目`，例如在 `[session.claude_settings]` 中写 `keys = ["!theme"]`。这些列表支持 workspace 级配置，改动下次 exec 生效。详见 [会话列表](docs/user/configuration.md#会话列表)。

### 新增

* managed `agy` 会话开箱支持 agy-powerline：宿主按安装器默认位置 `~/.agy-powerline/` 安装时，脚本与配置每次 `agy` exec 复制进容器，`statusLine` 改用容器内的 `node` 运行同一脚本，`exec` 部件（如 `hostname -s`）可用。宿主卸载后，容器内副本在下一次 `agy` 会话中删除。自定义 `AGY_POWERLINE_HOME` 不受支持，`doctor` 会告警。详见 [配置](docs/user/configuration.md#会话附属文件)。
* `[session.agy_settings] keys` 默认加入 `statusLine`。首词引用宿主路径（含 `/`、`~`、`$`）且不是 agy-powerline 的命令被丢弃并记录 `statusline-dropped`，规则与 Claude、Grok 一致。

### 变更

* 宿主配置和附属投递使用统一的读取规则。指向 workspace 内的 dotfiles 链接仍可使用，路径进入容器可写目录后必须留在该目录内。旧 run 布局需先运行 `agentbox upgrade --all`。
* 新建及替换的 workspace 容器禁用创建设备节点。迁移 `/tmp` 时，无法创建的设备条目会跳过并告警。
* grant 拒绝 `~/.agy-powerline` 及其子路径。`manage` 与 `doctor` 对位于 HOME 敏感目录内的 workspace 提示容器可写。
* ccstatusline 配置改为内置投递，`[[session.files]]` 默认为空，用户条目追加在内置投递之后，不再替换默认值。此前写了其他 `[[session.files]]` 条目的配置现在也会投递 ccstatusline 配置（宿主文件存在时）。
* 与内置目标和来源都相同的旧条目视为重复并忽略，`config check` 以 info 提示，无需迁移；给内置目标指定其他来源为配置错误（退出码 95）。
* `doctor` 的 Files 段列出内置条目，Agy 段报告 `statusLine` 的投影结果与 agy-powerline 文件状态。

### 修复

* 可选附属文件存在但无法读取（含被统一读取规则拒绝）时，会话此前不显示任何提示；现在记为 `aux-file-skipped`，`agentbox logs` 给出处理建议。未归入已知类别的配置告警以 `config-warning` 显示，不再被丢弃。
* 已停止的容器因 bind 源（如 grant 挂载目录、CUDA Toolkit 目录）缺失无法启动时，此前 `grant apply` 也无法去掉该挂载，替换在确认前失败。现在若缺失的源都不在新容器的挂载中，不再启动旧容器：确认中 `/tmp` 显示为未知，`/tmp` 随其他变更经 commit 保存进新容器，耗时与 v2.9.0 之前相同。缺失的源仍要挂载（如 `upgrade` 或 grant 未删除该挂载）时维持原有报错。以此方式开始的替换若中断，须用当前或更新的 CLI 重跑完成，较早的 CLI 续做时会因无法启动旧容器而报错。
* 新挂载遮挡已有文件的检查改为尽力而为。此前旧容器无法启动时检查报错，`grant apply` 不能在删除缺失挂载的同时加入新挂载。现在无法检查的路径标为 `not checked`，在遮挡确认中列出，确认后照常替换。替换 HOME、覆盖 CLI 状态或 `/run/agentbox` 的挂载仍始终拒绝。

### 迁移

**需要升级容器**：运行 `agentbox pull`，再对已有 workspace 运行 `agentbox upgrade`（或 `--all`），在原容器内更新 helper。此前创建的容器未禁用创建设备节点，`status` 与 `doctor` 会提示 `agentbox grant apply`，运行后替换容器并保留可写层。`/tmp` 中无法重建的设备条目会跳过并告警。

配置中有 `[session.env_passthrough]` 的，按上文破坏性变更改写为 `[session] env` 后再运行会话。

## v2.9.1-alpha.1

### 修复

* v2.8.0-alpha.1 中断的 `upgrade` 或 `grant apply`（尚未创建新容器）在 v2.9.0-alpha.1 上以 `target image helper is incompatible` 失败，无法续做。现在会放弃这次未完成的操作（旧容器未被改动），删除其中间镜像，以当前配置的镜像重新规划并照常确认。已创建新容器之后才中断的旧操作仍需用启动它的 CLI 版本完成，错误信息会说明。

## v2.9.0-alpha.1

### 变更

* 保存可写层的容器替换（`grant apply` 换容器、`upgrade` 迁移旧布局容器）不再把 `/tmp` 放进 commit 与 save：`/tmp` 由容器 helper 打包到宿主，清空后再保存，在新容器中原样恢复（属主、权限、mtime、xattr、硬链接、软链接、FIFO、设备节点；socket 与挂载点除外）。`/tmp` 存有大量文件时替换明显加快。
* 替换前列出 `/tmp`、其他改动、已有快照层与所需宿主临时空间并询问 `Continue? [y/N]`；空间不足时在确认前退出，不做改动。非交互时须 `--yes`，否则退出 2；`--all` 汇总后统一确认。已停止的容器为统计 `/tmp` 会被临时启动，随后恢复停止。
* containerd image store（含 Docker Desktop 默认配置）只做一轮 `docker save`，不再先尝试注定被拒的归档；上层不再另写未压缩副本。
* 替换各阶段（导出 `/tmp`、清空、commit、save、合并、load、导入 `/tmp`）输出进度，数据阶段每 30 秒报告已处理字节数与速率。
* 失败、Ctrl-C 或 SIGTERM 时，旧容器的 `/tmp` 与运行状态恢复，临时文件删除；临时文件改放 `~/.local/state/agentbox/tmp/`，不再放宿主 `/tmp`。被 SIGKILL 中断后，重跑同一命令会等待 Docker 结束未完成的 commit，再导回或续做。
* 容器 helper 协议升至 8（新增 `/tmp` 转移子命令）；会话附属文件清单格式不变。

### 迁移

**需要升级容器**：运行 `agentbox pull`，再对已有 workspace 运行 `agentbox upgrade`，在原容器内升级 helper，不换容器。尚未迁移到 v2.8.0-alpha.1 布局的容器仍需替换，按上述新流程进行；旧版本 CLI 中断留下的替换（尚未创建新容器）会删除其含 `/tmp` 的中间镜像后重新开始。

旧版本中断替换后残留在宿主临时目录的 `agentbox-flatten-*` 文件不会自动清理，确认没有正在运行的维护命令后可手动删除。

## v2.8.0-alpha.1

### 新增

* 默认网络的 loopback 环境代理（如 `http://127.0.0.1:7890`）经 `docker exec` stdio 隧道转发到宿主，默认 `env_passthrough` 新增 `ALL_PROXY`/`all_proxy`；会话结束后后台进程仍可使用已登记的代理，`status`/`doctor` 可检查隧道，容器端口冲突时自动改写本次会话的代理变量。详见 [配置](docs/user/configuration.md#默认网络的宿主-loopback-代理)。

### 变更

* 容器不再挂载整个 run 目录：其中 `rw/` 挂到 `/run/agentbox`（会话文件与 uv 链接 socket），`ro/` 只读挂到 `/run/agentbox/ro`，宿主控制 socket 与代理登记表不进入容器。容器内的工具与包管理器配置路径随之移到 `/run/agentbox/ro` 下（如 `/run/agentbox/ro/tools/bin`、`/run/agentbox/ro/config/uv.toml`）；旧路径经兼容软链接仍可访问。
* 容器 helper 协议升至 7。
* 安全修复：宿主不再跟随容器在 run 目录可写部分（旧布局为整个 run 目录）放置的软链接或 FIFO，会话文件、凭证、锁与清理都限定在该目录内；被替换的条目在下次会话时就地修复，无需停止容器。

### 迁移

**需要升级容器**：对已有 workspace 运行 `agentbox upgrade`（或 `--all`）。由于 run 目录不再整体挂载，此前创建的每个 managed 容器都会被替换：与容器布局迁移相同，先保存当前可写层，再以新挂载布局创建容器（执行计划显示 `move to the container name ... and save container changes as base + 1 layer`）；跨主版本升级时按原有流程创建新系统环境并重放系统变更。HOME 保留。升级前 `status`、`doctor` 把这类容器标为待升级，会话给出 `upgrade` 提示。

未升级的容器仍可使用，但：

* loopback 代理变量照旧不转发，提示 `dropped-proxy`；
* helper 协议 6 的容器中，需要必需附属文件的 managed 会话（`agy` 与 Grok 的全部会话，以及配置了非可选 `[[session.files]]` 的会话）以退出码 92 失败并提示升级；其余会话照常启动。

## v2.7.0-alpha.1

### 新增

* 支持 Antigravity CLI（`agy`）作为第四个受管 CLI：`agentbox setup` 安装 `agy` shim；`update`、`install`、`changelog`、`help`、`--help`、`-h`、`--version` 默认在宿主执行；macOS 宿主按宿主 `agy --version` 从 GitHub release 下载对应的 Linux 产物并校验 SHA-256。详见 [配置](docs/user/configuration.md#antigravity-cliagy)。
* `agy` 宿主 OAuth 凭证透传：未设置 `GEMINI_API_KEY` 时，使用宿主已登录的个人 Google 账号。凭证每次会话从宿主（macOS Keychain、Linux Secret Service 或 `~/.gemini/antigravity-cli/antigravity-oauth-token`）读取，只在会话期间存在于容器内，会话结束后尽力删除，不回传宿主。企业账号、ADC 与会轮换 refresh token 的账号不支持。
* `agy` API Key 模式：设置 `GEMINI_API_KEY`（可选 `GOOGLE_GEMINI_BASE_URL`）时使用，两种模式互斥、不静默回退。
* `[session.agy_settings] keys`（默认 `["model"]`）从宿主 `settings.json` 投影白名单键；`permission = "full"` 时以 `toolPermission = "always-proceed"` 起始。
* `agentbox doctor` 新增 Agy 段（只检查凭证条目是否存在，不读取值）；日志新增 `agyCredentialSource`。

### 变更

* grant 拒绝挂载宿主 `~/.gemini`；workspace root 与 grant 不得覆盖 `~/.gemini/antigravity-cli`。
* 以下环境变量不再转发进容器，即使列入 `env_passthrough`：`AGY_CLI_FORCE_FILE_TOKEN_STORAGE`、`AGY_CLI_DISABLE_AUTO_UPDATE`（由 Agentbox 固定注入）、`AGY_ACCOUNT`、`AGY_ADC_AUTH`、`GOOGLE_APPLICATION_CREDENTIALS`、`GOOGLE_GENAI_USE_VERTEXAI`，以及前缀 `ANTIGRAVITY_`、`AGY_LLM_GATEWAY_`。默认 `env_passthrough` 新增 `GEMINI_API_KEY`、`GOOGLE_GEMINI_BASE_URL` 与前缀 `AGY_CLI_`。
* 容器 helper 协议升至 6（支持必需的会话期文件与其清理）。

### 迁移

**需要升级容器**：运行 `agentbox pull`，再对已有 workspace 运行 `agentbox upgrade`。未升级的容器中，需要必需附属文件的 managed 会话（`agy` 与 Grok 的全部会话，以及配置了非可选 `[[session.files]]` 的会话）以退出码 92 失败并提示升级；其余会话照常启动，只提示附属文件未安装。HOME 保留。

## v2.6.0

### 新增

* `agentbox pull`：不需要 managed workspace，拉取配置的 base 镜像、其环境 manifest，配置了 `[proxy]` 时还拉取代理镜像；进度写到 stderr，成功后在 stdout 列出已拉取的镜像。任一拉取失败时退出 1（即使本地已有该镜像）。不接受参数，不修改 workspace、grant 或容器。建议在首个 GUI 会话之前运行，避免首次创建容器时拉取镜像导致超时。
* 用户文档改为中文并拆分为安装、使用、配置、Python、GPU、故障排查与迁移说明，随每次发布同步到本仓库；新增 MIT 许可证（覆盖发布的二进制与文档）以及 bug 报告、功能建议的 issue 模板。

### 变更

* base 镜像不在本地时，`agentbox doctor` 与 `agentbox list` 的提示改为建议运行 `agentbox pull`。
* release notes 改为取自 CHANGELOG 中对应版本的一节。

### 迁移

无需额外操作。本版本只更新 CLI，环境与 v2.6.0-alpha.1 相同。旧文档中的 `agentbox image pull` 已不存在，改用 `agentbox pull`。
