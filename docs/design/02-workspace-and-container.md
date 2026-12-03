# Workspace 与容器

Linux rootless 的 `uv = true` 容器自 helper 协议 5 起支持 uv 链接(当前 helper 协议为 8)。`tools/bin/uv`、`uvx` 指向镜像内 `/usr/local/bin/agentbox-exec` 的启动器角色，再执行宿主工具层映射的 uv。启动器以 seccomp 用户态通知代办缓存到 workspace、同路径 rw grant 或 HOME volume 的链接；宿主代办按登记范围校验真实源与目标。每容器 socket 发布在 run 目录中容器可见的读写部分(`rw/`;旧布局为 run 目录根)的 `uv-link.sock`，容器内路径均为 `/run/agentbox/uv-link.sock`。宿主 `uv python dir` 在创建时记录于 label `agentbox.uv-python`（不入 grant digest），以同路径只读挂载；启动器把显式 `uv python install`、`upgrade` 经同一 socket 转交宿主代办，以宿主 uv 安装到该目录，`uninstall` 在容器内拒绝（计划 261029）。旧容器须经 `agentbox upgrade` 原地升级 helper；协议错位拒绝 managed 调用，包括未授权 uv 的容器。

## 1. 路径一致

宿主与容器内 workspace 路径必须完全一致:

```text
Host:       /Users/alice/src/project
Container:  /Users/alice/src/project
```

不映射到 `/workspace`。Linux 中 `/Users/alice/...` 只是普通路径,同路径 bind mount 直接可用,容器内的父目录由 Docker 自动创建。路径一致避免 ACP cwd translation、diff/diagnostic path mismatch、resume mismatch 等一整类问题。

向容器注入明确 metadata,避免 agent 错误推断宿主 OS。

## 2. Canonicalization

workspace identity 基于 canonical path,规则:

* 展开 `~`、相对路径、`.`/`..`、trailing slash;
* 经 **文件系统** 解析 symlink(realpath),不做纯词法处理;
* macOS 上 `/tmp` → `/private/tmp` 等按 realpath 结果;
* 大小写:取目录项在磁盘上的真实大小写(macOS APFS 默认不区分大小写,`/Users/Alice` 与 `/Users/alice` 必须得到同一 canonical path);不得无条件 lowercase,Linux 区分大小写;
* Unicode 归一化为 NFC 后再参与 hash;
* macOS 上需检查路径位于 Docker 可共享目录(`/Users`、`/Volumes`、`/private`、`/tmp`),否则 `manage` 报错。

mount source 与 target 都使用 canonical path。若用户传入的路径经 symlink 解析后与 canonical 不同,`manage` 应提示实际使用的 canonical 路径;AionUI 中也应打开 canonical 路径。

## 3. Workspace identity 与容器名

```text
workspace-id = hex(sha256("v1\0" + canonical-path + "\0" + profile-name))
short-hash   = workspace-id[:12]
container    = <project>-managed-<short-hash>
hostname     = managed-<label(project)>[-<label(profile)>]   profile ≠ default 时附加
```

`project` 取 canonical root 最后一级目录,sanitize:转换非 `[a-z0-9_.-]` 字符为 `-`、lowercase、限制 32 字符。容器名只为可读性,冲突时由 label 判定。

hostname 只用于显示(statusline、shell prompt、`uname -n`),按 RFC 1123 单标签生成:`label` 把 `project` 或 profile lowercase,非 `[a-z0-9]` 字符换成 `-`,合并连续 `-`,去掉首尾 `-`,空串用 `ws`;整体截断到 63 字符并去掉尾部 `-`。不含 `.`,否则 `hostname -s` 与 bash `\h` 只显示第一段。不带 short-hash,不同路径的同名目录可能得到相同 hostname,身份仍由 label 判定。

## 4. Docker labels 是权威 metadata

```text
agentbox.managed=true
agentbox.schema=2
agentbox.generation=<n>
agentbox.compat-epoch=<n>
agentbox.revision=<n or empty>
agentbox.workspace=<canonical-path>
agentbox.workspace-id=<full-id>
agentbox.project=<project>
agentbox.profile=<profile>
agentbox.image=<image tag>
agentbox.image-digest=<sha256>
agentbox.grants-digest=<sha256>
agentbox.created-by=agentbox
agentbox.home-layout=shared-volume-subpath-v1
agentbox.home-volume=agentbox-homes-v1
agentbox.home-id=<full-workspace-id>
agentbox.run-serial=<n>
agentbox.run-layout=2
```

容器发现一律用:

```text
docker ps -a --filter label=agentbox.workspace-id=<id> --format '{{json .}}'
```

用户 `docker rename` 后仍能正确识别。所有 docker 输出用 JSON 解析,不解析人类可读格式。

不维护 SQLite;Docker labels 加少量 host 状态足够。

## 5. Managed image

* **所有 workspace 共用一个镜像**;
* 镜像基于 Debian trixie 的 `node:22-trixie-slim`，保留 Node、Python、系统开发工具、`agentbox-exec`、tini 与 sudo；CLI、ccstatusline、uv/uvx 和 gh 由宿主统一工具层提供，不再安装进镜像。
* 镜像与宿主 CPU 架构一致:多架构 manifest 按宿主平台自动选取 amd64 或 arm64,不支持跨架构模拟运行;
* 镜像由 CI 构建并发布到 GHCR 公开包 `ghcr.io/<owner>/agentbox-base`:linux/amd64 与 linux/arm64 各在原生 runner 上构建,再合并为多架构 index;`make image` 可本地构建同 tag 产物,`DEBIAN_MIRROR=<host>` 可指定 Debian 镜像源(写入镜像 apt 源,CI 产物保持官方源);
* CLI 版本跟随宿主，日常工具缺失时使用 release manifest `tools` 中固定的版本、GitHub release 平台产物及 SHA256；表来源为 `environment/tools.json`，由 `make tools-pin` 生成、CI 下载校验。macOS 下载 Linux 产物，Linux 优先硬链接宿主安装；ccstatusline 是与平台无关的单文件 JS，两种宿主都复用宿主安装，不下载；Linux 宿主与镜像架构不一致时创建容器报错。下载只用显式 `tools.mirrors` 与代理环境变量。
* 工具层根目录按一次性创建参数只读挂载到 `/opt/agentbox/tools`；工具升级只发布新的版本子目录并原子切换 `<tool>/current`，每个工具保留当前与上一个版本，RunDir 软链接经 `current` 指向工具，不要求重建。单个工具准备失败时退回已发布版本并警告，不阻止容器启动。镜像更新只更新运行环境与 helper。
* workspace grant 顶层 `uv = true` 在 Linux rootless 下启用宿主 uv 缓存复用，默认关闭。宿主用户进程用 fuse-overlayfs 挂出只读 lower 与用户私有 upper 的联合视图；固定父目录 `$XDG_CACHE_HOME/agentbox/uv/mnt`（默认 `~/.cache/agentbox/uv/mnt`）以 `readonly,bind-recursive=writable,bind-propagation=rslave` 挂到 `/opt/agentbox/cache/uv`。容器 label `agentbox.uv=true` 决定生成配置中的固定 `cache-dir`，挂载不可用时仍保持该路径。授权变化通过 grant digest 标记 `stale-grant`，`agentbox grant apply` 换容器生效；新容器显式覆盖 label，撤销后无挂载。rootful 创建时报配置错误，macOS grant 校验拒绝。Docker 绑定选项需 ≥ 25；宿主父挂载与 daemon namespace 需支持子挂载传播。
* 镜像层使用 zstd 压缩,拉取要求 Docker ≥ 23 或 containerd ≥ 1.5;
* 当前镜像 tag 与 digest 记录在 `config.toml`,创建容器时写入 label;
* 发布镜像带 `compat_epoch` 与 `revision`(GHCR 环境 manifest 绑定 digest、组件版本与 migration 链)。同一 epoch 内用 `agentbox upgrade` 在现有容器中跑 migration,不换容器;epoch 变化时 `agentbox upgrade` 用新镜像创建容器,经 y/N 确认,不保留旧容器。本地构建没有 revision,显示 `unversioned`;
* `agentbox upgrade` 自动拉取所需的发布镜像和 manifest;`agentbox list` / `status` 用已应用 epoch/revision 判断升级类型,不以旧 base digest 单独要求换容器;
* 没有单独的预拉取命令:首次创建容器时若镜像不在本地则自动拉取,向 stderr 输出进度;需要预先创建时在终端运行 `agentbox manage` 并回答 y,或运行 `agentbox exec PATH -- true`;
* `--version` 探测始终走宿主；版本一致性由统一工具层保证，见 `01` 第 8 节。

## 6. 容器创建参数

```text
docker create
  --name <container>
  --init
  --cap-drop MKNOD
  --hostname <hostname>         第 3 节
  --label ...
  --user <host-uid>:<host-gid>  rootful;rootless 为 0:0
  -e HOME=<host-home>
  -e USER=<host-user>
  -e AGENTBOX_MANAGED=1
  -e AGENTBOX_WORKSPACE=<canonical>
  -e AGENTBOX_WORKSPACE_ID=<id>
  -e AGENTBOX_PROJECT=<project>
  -e AGENTBOX_PROFILE=<profile>
  -e AGENTBOX_HOST_PLATFORM=darwin|linux
  -e AGENTBOX_GUEST_PLATFORM=linux
  --mount type=bind,src=<canonical>,dst=<canonical>
  --mount type=bind,src=<host-run-dir>/rw,dst=/run/agentbox
  --mount type=bind,src=<host-run-dir>/ro,dst=/run/agentbox/ro,readonly
  --mount type=volume,src=agentbox-homes-v1,dst=<host-home>,volume-subpath=homes/<workspace-id>/home,volume-nocopy
  --mount type=bind,src=<mount>,dst=<mount>[,readonly]   每个 workspace grant 挂载(第 15 节)
  --device <dev>                每个 workspace grant 设备,仅 Linux 宿主
  --group-add <gid>             设备属组,仅 Linux 宿主
  --gpus all                   仅 Linux 且 grant gpu = true
  <image> sleep infinity
```

要点:

* **bind 源**:bind 挂载一律用 `--mount`。`-v` 的源缺失时 dockerd 会在宿主静默创建 root 属主的空目录,`--mount` 则拒绝。`--mount` 按 CSV 解析,含逗号或双引号的字段整体加引号。本规则之前创建的容器仍以 `-v` 记录(`HostConfig.Binds`),读取挂载时与 `--mount` 合并比较,不因此判为过期;启动已停止的容器前逐个检查 bind 源,缺失时报错并提示恢复该路径,或从 grant 中删除该挂载后 `agentbox grant apply`,不调用 `docker start`。status/doctor 对已停止的容器做同一检查(只 stat 源路径),缺失时以与启动前预检相同的文案报告为阻止;运行中容器的挂载已生效,不检查;
* **hostname**:`managed-<project>[-<profile>]`(第 3 节),让宿主与容器共用的 statusline 配置能区分两边;不参与身份判定,不写 label,`validateCandidate` 也不校验。实际值从 `docker inspect` 的 `Config.Hostname` 读取,与推导值不符(如本功能之前创建的容器,Docker 默认用容器 ID 前 12 位)时 `list` / `status --details` / `doctor` 标 `stale-hostname`,`agentbox upgrade` 后生效。snapshot 镜像携带的旧 hostname 被显式 `--hostname` 覆盖;
* **PID 1**:`--init` 提供 tini 收割孤儿;主进程 `sleep infinity` 保持容器 running 以供 exec;
* **运行用户**:镜像构建时删除继承的 `node` 用户、组及 `/home/node`,不设置 `USER` 或 `ENV HOME`。rootful Docker 以 `--user <host-uid>:<host-gid>` 运行 CLI;rootless 使用 `0:0`,映射当前宿主用户。两者 `USER`、`HOME` 均为宿主值。模式按进程缓存,由 `docker info.SecurityOptions` 的 `name=rootless` 判定,检测失败报错;rootless 要求当前 Docker 端点为当前 uid 拥有的 unix socket,SSH/TCP 或他人的 daemon 拒绝。容器用户比对随模式改变而要求重建;status/doctor 检测失败时仅标用户项未知。宿主 uid 为 0 仍拒绝 manage 与 create;
* **rootless Claude**:`agentbox-exec --` 在 euid 为 0 且环境未设置 `IS_SANDBOX` 时注入 `1`,已有值保留,非 root 不注入。所有 CLI 会话都经 wrapper,包括 AionCore 的 `--allow-dangerously-skip-permissions`。该开关未文档化,Claude 升级须复验;失败直接报错。create 不写该变量,避免 commit 后跨模式残留,评估也不比较该变量;
* **`/run/agentbox`**:宿主 run 目录 `~/.local/state/agentbox/run/<id12>/<serial>/` 本身不挂载,label `agentbox.run-layout=2` 标记以下布局。容器可写的放 `rw/`,挂到 `/run/agentbox`(`exec/`、`files/`、`uv-link.sock`);容器只读的放 `ro/`,只读挂到 `/run/agentbox/ro`(`tools/`、`config/`、`tools.json`、`container.json`),挂载点 `rw/ro` 由宿主创建;其余为宿主专用文件,留在根目录(`reaper.lock`、`reaper.sock`、`proxy-forward.json`、`tunnel.log`、`gpu-driver`、`aux-protocol`、`proxy-route`、`resolv.conf`、`grants.json` 等),不进入容器。两部分均为目录挂载,宿主以 rename 原子替换的文件容器立即可见。不是 tmpfs,内容随容器 stop/start 保留;`container.json` 在每次 create 与 start 前由宿主写入。宿主同时在 `rw/` 写入 `tools`、`config`、`tools.json`、`container.json` 指向 `ro/` 的相对软链接,使旧路径 `/run/agentbox/tools/bin`、`/run/agentbox/config/*` 等在容器内继续可用:`agentbox upgrade` 迁入新布局的容器保留旧镜像层中的 `/etc/uv/uv.toml`、`/etc/pip.conf` 与 profile.d,并可能仍运行协议 6 helper。软链接位于容器可写部分,只影响容器自身视图,宿主不跟随;
* **容器可写部分的宿主访问**:容器可把 `rw/` 内任意条目(`exec/`、`files/`、`files/snapshots`、`exec/<exec-id>.lock` 等)换成指向任意宿主路径的软链接或 FIFO、设备。宿主对 `rw/` 的一切读写、加锁、列目录与删除都经限定在 `rw/` 上的目录句柄(`os.Root`)以相对名进行,任何软链接都不能离开 `rw/`;该句柄只开在 `rw/` 上,不开在 run 目录根上,因此 `rw/exec -> ..` 之类的相对链接也到不了宿主专用文件。会话期发现条目类型不对(软链接,包括指向 `rw/` 内部的;FIFO;设备;该是目录处为文件)时就地修复:只删除条目本身(从不跟随,不递归删除),再重建目录或文件,会话照常进行,不停止容器;容器抢先重新放置时操作仍受句柄限定。修复后仍失败,或该是文件处是真实目录(不删除其内容),会话以 92 失败,原因只给出条目名。容器启动前 `prepareRunDir` 同样修复 `exec/`、`files/`、`files/snapshots`、`ro` 挂载点与兼容软链接;reaper 不修复,遇到非真实目录的 `exec/` 或非普通文件的锁直接跳过;
* **旧布局**:没有 `agentbox.run-layout` label 的容器把整个 run 目录可写挂到 `/run/agentbox`。宿主对其继续把 `exec/`、`files/`、`tools/`、`config/`、`tools.json`、`container.json` 写在 run 目录根,会话照常运行;此时整个 run 目录都按上一条的容器可写部分对待,根目录的宿主文件(`reaper.lock`、`aux-protocol`、`gpu-driver`、`proxy-route`、`grants.json`、`proxy-forward.json`)同样经句柄读写,不跟随链接、不在 FIFO 上阻塞;代理 workspace 的 `resolv.conf` 由 dockerd 在每次启动时解析为挂载源,因此启动前若它不是普通文件则拒绝启动并提示 `agentbox upgrade`;不为其创建 `reaper.sock`,loopback 代理转发以 92 拒绝并提示 `agentbox upgrade`。`agentbox upgrade` 以新 generation 的 run 目录替换容器,迁入新布局;
* **容器内 root**:镜像安装 `sudo`,`/etc/sudoers.d/agentbox` 为 `ALL ALL=(ALL:ALL) NOPASSWD: ALL`,默认开启、不提供开关。rootful 主进程是非 root 用户;rootless 主进程已是容器 UID 0,sudo 不增加宿主权限。workspace 容器丢弃 MKNOD，容器内即使使用 sudo 也无法创建字符或块设备节点。FIFO 和 Docker 注入的设备继续可用。安全含义见 `00` 第 5 节;
* **passwd 条目**:sudo 要求当前 uid 存在于 `/etc/passwd`。Linux 与 macOS 均在每次 create 后、首个会话前,以 `docker exec -u 0 <container> agentbox-exec --ensure-user <uid> <gid>` 补齐 passwd/group 条目。wrapper 从 create 时固化的 `USER`、`HOME` 读取用户名和 home;gid 已存在时沿用组,否则新增组,但组名被其他 gid 占用时报错;uid 已存在时只有用户名与 home 均匹配才视为幂等,uid 或用户名冲突也报错。wrapper 创建 HOME 并在属主不符时将目录本身改为目标 uid:gid,不递归修改 volume 内容。rootless 的目标为 `0:0`,将宿主用户名的 UID 0 条目插入 passwd 首行,保留原 root 条目,补齐禁用密码的 shadow 条目;按 UID 查询返回宿主名与 HOME,按名查询 root 仍可用。首个 UID 0 条目已是其他名称或 HOME 则拒绝,相同内容幂等。条目位于容器可写层,stop/start 保留,recreate 后重新补齐。任何 ensure-user 失败都删除刚创建的容器并报错;
* **rootless 限制**:重复 UID 0 会令 `pwck`、`useradd` 等账户工具告警;假定 UID 0 名为 root 或拒绝 root 的工具需自行处理。切换其他 UID 的进程可能在宿主挂载生成 subuid 属主文件,由容器内 root 清理。不递归 chown workspace 或开放全局权限。HOME 初始化和辅助容器也使用 `0:0`;helper 协议升级要求重建镜像。
* **security-opt**:不设 `--security-opt`,维持 Docker 默认 seccomp 与 AppArmor。容器即隔离边界,不额外创建 user namespace(rootless daemon 自带映射),也不支持嵌套 bwrap。内层沙箱与审批起始默认由第 8.6 节写入各 CLI 配置,不插模式 flag;
* env、挂载、设备只在 create 时固化,profile、metadata 或 workspace grant 变更需要 recreate。workspace 文件里的 `permission`(第 8.6、15 节)每次 exec 读取,不用 recreate。

rootless 的 `network = "proxy"` 在创建、维护与 `agentbox proxy` 子命令执行前拒绝;status/doctor 报告不支持,不探测 keeper/sidecar。rootful 代理 grant 的 create 另加 `--network agentbox-proxy`、network/topology label 和本容器 resolv.conf 的只读挂载;网络先于 docker create 创建。启动经临时 NET_ADMIN helper 注入路由,workspace 不获得该 capability。详见 [06](06-network-proxy.md)。

## 7. 文件系统模型

默认 bind mount workspace root,以及 run 目录的 `rw/`(读写,`/run/agentbox`)与 `ro/`(只读,`/run/agentbox/ro`)两部分,不挂载 run 目录本身(第 6 节)。`proxy-forward.json`、`reaper.sock`、`tunnel.log` 等宿主专用文件不进入容器。容器 `$HOME` 的路径与宿主 HOME 相同,但内容来自共享 named volume `agentbox-homes-v1` 的子路径 `homes/<workspace-id>/home`,**不**自动挂载宿主 HOME、SSH 目录、cloud credentials、browser profile、keychain,也**不**把卷根或 `homes/` 挂给普通 workspace 容器。workspace root 不得等于宿主 HOME 或为其祖先,也不得覆盖该 workspace 的 CLI 状态路径(`~/.claude`、`~/.claude.json`、`~/.codex`、`~/.grok`、`~/.gemini/antigravity-cli`)。容器自身的 Linux root filesystem 正常可见。

卷由 Agentbox 打标签(`agentbox.managed`、`agentbox.home-layout=shared-volume-subpath-v1`、`agentbox.created-by=agentbox`);已存在的同名卷若缺这些标签则拒绝接管。创建 workspace 容器前,短命 root 辅助操作初始化卷顶层 `homes/` 的属主,随后宿主 UID/GID 的辅助容器把整卷挂在 `/agentbox-homes`,创建并校验 `homes/<id>/home` 与 `identity.json`(不含凭据或对话)。`volume-subpath` 要求该子目录预先存在;当前 Docker Engine 不支持此参数时创建前失败,不回退到共享 HOME 或宿主 bind mount。缺 `agentbox.home-layout` 的旧容器显示 `legacy-shared-home`,继续使用旧的 `agentbox-home-<profile>` 卷。`upgrade` 后改用新 HOME,旧历史不会随之转移;确认不再使用后按计划文档第 5 节显式清理旧卷。

额外的宿主路径与设备只能经 workspace grant(第 15 节)显式授予。

容器自身的 root filesystem(可写层)可由 agent 经 `sudo` 修改,例如 `sudo apt-get install` 补齐工具链所需的动态库。这些修改随容器 stop/start 保留,也随同一 epoch 的 `upgrade` 与 `grant apply` 保留。跨 epoch 的 `upgrade` 不合并旧可写层(经 y/N 确认),`reset` 丢弃可写层;旧容器不保留。

workspace 或 grant 挂载位于宿主 HOME 内时,挂载点嵌套在本 workspace 的 HOME 子目录中。create 前,只挂 HOME 卷的辅助容器以容器用户补建这些挂载点及其中间目录(已有路径不改,遇到 symlink 或非目录即停止,余下交给 Docker),避免 rootful dockerd 把它们建成 root 属主,导致容器内不可写、删除 HOME 时删不掉。普通容器只挂载自己的 `homes/<id>/home`,看不到其他 workspace 的 HOME。不影响当前容器已挂载 workspace 或 grant 内的正常操作。

删除 HOME(`unmanage` 确认删除或 `--delete-home`)的辅助容器以 root 运行,不跟随 symlink,先删除 `identity.json` 以外的内容,最后删除 `identity.json`;中途失败时条目仍可识别,修复后可重试。`identity.json` 已缺失或无效的条目 Agentbox 不删除,只报告原因并给出手动删除命令。

## 8. Agent config 与凭据

宿主进程读取要投影到容器的输入时，路径解析进入任一容器可写根后，后续解析始终限于最外层可写根，且只读取普通文件。根集合含已登记的 workspace、当前或仍挂载的可写 grant、容器可写的 run 路径和 uv 共享缓存。旧 run 布局要求先运行 `agentbox upgrade` 迁移。文件凭据另外要求由当前用户拥有，并拒绝路径中的符号链接。

* 容器内 `$HOME` 与宿主 HOME 路径相同,由 **共享 named volume** `agentbox-homes-v1` 中 `homes/<workspace-id>/home` 承载,内容不同于宿主 HOME。Claude 的 `~/.claude`、Codex 的 `~/.codex`、Grok 的 `~/.grok`、Agy 的 `~/.gemini/antigravity-cli` 都落在该 workspace 自己的 HOME 里,重建容器后仍可用,其他 workspace 看不到。宿主配置仍按白名单每次 exec 投影进去;
* 不 bind mount 宿主 `~/.claude`、`~/.codex`、`~/.grok`、`~/.gemini`、`~/.config`,也不整份复制宿主配置文件;
* 宿主 agent 配置按三类**透传项目**进入容器,每次 `docker exec` 重新计算。环境变量和投影键可在全局与 workspace 两层追加或拒绝：
  1. **环境变量**:`[session] env`,规则与内置转发范围见 `03` 第 2 节。Claude 凭据、Grok 凭据与 Agy 的 API key(`GEMINI_API_KEY`)均走这一类,变量值不写进容器 env、label、Docker argv 或日志;
  2. **CLI 配置键**:Claude 从宿主 settings 投影白名单键(8.3 节);Codex 由受限配置桥生成有效配置(8.1 节);Grok 由受限配置桥生成 `$HOME/.grok/config.toml`(8.5 节);Agy 从宿主 `settings.json` 投影白名单键(8.7 节);
  3. **附属配置文件**:内置条目和 `[[session.files]]` 列出的宿主文件以宿主为准快照进容器 `$HOME`(8.4 节),例如 statusLine 命令 `ccstatusline` 的配置;
* API key 边界保持不变,不经配置键或用户附属文件透传:Claude 的 `env`、`apiKeyHelper` 等键在硬拒绝表中,Codex 凭据只来自 8.1 节的凭据来源解析,Grok 凭据与 Agy API key 只经 env passthrough(8.5、8.7 节);
* 审批起始默认与 Codex 内层沙箱由 Agentbox 写入各 CLI 配置通道(8.6 节),不从宿主投影对应保留键;
* 不支持容器内浏览器 OAuth 登录、ChatGPT access token 或 grok.com 浏览器登录。针对受支持的 CLI(目前为 `agy` 个人账号),允许经通用 OAuth 凭证透传层(`internal/oauthbridge`,8.7 节)读取宿主 Keychain / Secret Service / 文件中的 OAuth 凭证并按会话期投递进容器,会话结束尽力清理,不改变上述 API key 边界。

启用代理的 API 凭据网关时,以下桥解析的真实 key/endpoint 保留在宿主,exec 环境和 Codex base_url 投影替换为本次会话 token/网关地址。会话取消、容器停止、keeper 退出均撤销 token;见 [06 第 5 节](06-network-proxy.md#5-凭据网关)。`agy`(OAuth 与 API key 模式)暂不接入凭据网关:网关开启时 `GEMINI_API_KEY` 按网关规则被扣留不转发,`api-key` 模式因此在启动前以退出码 95 失败并提示取消 `GEMINI_API_KEY` 改用宿主 OAuth 或关闭网关,不静默回退到 OAuth。

### 8.1 Codex 配置桥边界

Codex 配置桥只支持“API key + OpenAI Responses-compatible provider”。输入:

1. 调用环境中的 `AGENTBOX_CODEX_BASE_URL` 与 `AGENTBOX_CODEX_API_KEY`(可选,managed 覆盖);
2. 宿主 `$CODEX_HOME/config.toml`;未设置 `CODEX_HOME` 时使用 `~/.codex/config.toml`;
3. 宿主 `$CODEX_HOME/auth.json`,只接受顶层非空字符串 `OPENAI_API_KEY`。

#### 凭据来源

endpoint 与 key 作为**一组**整体解析,不逐字段回退,避免把一处的 key 发往另一处的 endpoint:

| 来源 | 条件 | endpoint | key |
|---|---|---|---|
| `env` | 两个变量都已设置(去除首尾空白后非空) | `AGENTBOX_CODEX_BASE_URL` | `AGENTBOX_CODEX_API_KEY` |
| `host` | 两个变量都未设置 | 宿主所选 provider 的 `base_url`(见下) | 宿主 `auth.json` |
| — | 只设置其中一个 | 启动 Codex 前报错,指出缺失的变量名 | |

* “调用环境”指调用 shim 的进程环境,不区分来源:AionUI 自定义环境变量、shell profile 中的 `export`、单次命令前缀均等价。在哪个启动环境定义、作用于哪些会话,由用户决定;
* 两个变量只由 Codex 配置桥消费。宿主 Codex 不读取 `AGENTBOX_*`,因此在调用环境中定义它们不改变 unmanaged 会话:managed 用 `env` 来源,unmanaged 仍按宿主 `~/.codex/` 运行。这是有意与 Codex 原生变量(`OPENAI_API_KEY`、`OPENAI_BASE_URL`)区分的原因——原生变量常被全局设置,会同时影响宿主 CLI 并在不知情时切换 managed 凭据;
* 两个变量都不原样透传进容器(`03` 第 2 节 `AGENTBOX_*` 护栏);key 按 8.2 节注入;
* `env` 来源不读取 `auth.json`;
* `host` 来源等同宿主 Codex 的原生行为:endpoint 取 `model_provider` 选中的自定义 provider 的 `base_url`,缺失则报错;选中内置 `openai`(`model_provider` 未设置或为 `"openai"`)时按宿主 Codex 的默认解析:宿主 `config.toml` 顶层 `openai_base_url`(非空时),否则 API-key 登录下的默认 `https://api.openai.com/v1`。已按 Codex 源码(rust-v0.156.1)复核:内置 provider 不读取 `OPENAI_BASE_URL` 环境变量;
* 两种来源的 endpoint 做同一校验:绝对 http(s) URL、不得内嵌 userinfo;
* 同一 workspace 从不同启动环境进入 managed 会话,可能得到不同来源(例如只在 AionUI 中定义了覆盖)。这是定义内的行为;本次生效的来源记入执行日志 `codexCredentialSource`(`04` 第 4 节),`doctor` 报告当前环境下的来源。两处只记来源名,不记 endpoint 或 key。

`auth.json` 是密码级文件。读取时必须拒绝 symlink,校验为当前用户所有的 regular file,限制文件大小,并严格解析支持的 JSON 形状。权限宽于 `0600` 时警告但不阻断。不得在日志、错误、argv 或容器持久文件中写入 API key。通用 OAuth 凭证透传(8.7 节)是明确划定的会话期例外:OAuth 凭证经 aux 清单投递到容器 `$HOME` 供本次会话使用,会话结束以及 reaper/容器启动时尽力删除,不回传宿主,且仅面向 refresh token 不轮换的个人账号。`host` 来源下,如果 `auth.json` 不存在、只含 OAuth token、使用 keyring/内存凭据或出现未知 schema,则在启动 Codex 前给出可操作错误,不做猜测或回退到其他来源。

#### 配置键投影

宿主 `config.toml` 只投影 `[session.codex_config] keys` 合并后允许的键,支持点分路径读取嵌套表。默认:

```text
model
model_reasoning_effort
model_verbosity
model_context_window
model_auto_compact_token_limit
disable_response_storage
personality
tui.status_line
tui.status_line_use_colors
```

值限于 string / bool / integer / string array;宿主值类型不受支持时不投影该键,记为提示(`03` 第 6 节)。宿主 config 中不存在的白名单键按设计不投影,不提示。以下保留键不得列入白名单,列入即为 Agentbox 配置错误,`config check` 与 managed 调用均失败(`04` 第 3.2 节):`model_provider`、`model_providers.*`(由下述 provider 收敛单独处理)、`profile`、`profiles.*`、`shell_environment_policy.*`、`mcp_servers.*`、`projects.*`,以及 `approval_policy`、`approvals_reviewer`、`sandbox_mode`、`sandbox_workspace_write.*`(`sandbox_mode` / `approval_policy` 由 8.6 节的生成块写入,不从宿主投影)。

#### Provider 收敛

两种来源都从 `model_provider` 选中的 provider 读取 `name`、`wire_api`、`supports_websockets`;`host` 来源另读取 `base_url` 作为 endpoint(上节)。初版要求 `wire_api = "responses"`,并拒绝 Azure、Bedrock、多 provider 切换等其他传输模式;命令取 token(`auth.command`)只在 `host` 来源下拒绝,`env` 来源不使用宿主认证,不受其影响。宿主 provider 中的 `env_key`、`requires_openai_auth`、bearer token、静态 header 和 `auth.command` 一律不投影。

有效 provider 由 Agentbox 收敛为:

```toml
model_provider = "OpenAI" # provider id 来自宿主允许字段

[model_providers.OpenAI]
name = "OpenAI"
base_url = "<凭据来源解析出的 endpoint>"
env_key = "AGENTBOX_CODEX_API_KEY"
wire_api = "responses"
supports_websockets = false
requires_openai_auth = false
```

Agentbox 把投影结果序列化为 Codex `-c key=value` 覆盖,不生成项目级 `.codex/config.toml`,不复制宿主 `config.toml`。模型/provider 投影与 8.6 节的沙箱/审批 `-c` 均先于原始参数注入,因此用户在原始命令中显式给出的 `-c`/`--model`/`--sandbox`/`--ask-for-approval` 仍可覆盖它;保护内部凭据的 shell 环境排除规则除外,不允许用户取消。`sandbox_mode` 与 `approval_policy` 不列入该拒绝表。

Codex 的 exec/review 自带 `-c` 时,shim 也向子命令配置组写入桥的默认项,避免子命令取代全局配置后丢失 provider、网关 endpoint 和 key exclusion。调用者普通配置仍在默认项之后生效。

### 8.2 Codex key 进程注入

Agentbox 按 8.1 节解析出 API key 后(`env` 来源取调用环境,`host` 来源取 `auth.json`),在内存中把它作为 `AGENTBOX_CODEX_API_KEY` 的值,按名覆盖写入 docker 客户端环境。容器内该变量只可能来自配置桥:通用透传护栏仍拒绝全部 `AGENTBOX_*`,调用环境中的同名变量只作为 8.1 节的输入被消费,不绕过凭据来源解析(例如只设置 key 不设置 endpoint 时报错,而不是原样转发)。注入必须使用 `03` 第 2 节的 `docker exec -e NAME` 方式,不得把值写入 Docker argv。

Codex 本身需要该变量,但它启动的 shell/tool 子进程不应继承它。AionUI 当前使用 legacy `shell_environment_policy.include_only=[]`,因此 Agentbox 在同一 legacy 机制中强制附加:

```text
-c 'shell_environment_policy.exclude=["AGENTBOX_CODEX_API_KEY"]'
```

在 AionUI 迁移到 `shell_environment_policy.filters` 后,Agentbox 应与之同步迁移,不在同一配置层混用 legacy 数组与新 filters map。

### 8.3 Claude settings 投影

* 输入:宿主 `$CLAUDE_CONFIG_DIR/settings.json`,未设置时 `~/.claude/settings.json`;缺失即空投影。存在但不可读或 JSON 解析失败时会话以退出码 95 失败:宿主 Claude 读同一文件同样会出错,空投影只会掩盖问题。错误信息与日志只含文件路径与行列位置,不含原文片段(文件的 `env` 键可能含 key,`04` 第 5 节);
* 只取 `[session.claude_settings] keys` 列出的顶层键,默认 `model`、`statusLine`、`theme`;宿主 settings 中不存在的白名单键按设计不投影,不提示;
* 保留键:`env`、`hooks` 及 hook 相关键、`permissions`、`apiKeyHelper`、`awsAuthRefresh`、`awsCredentialExport`、`otelHeadersHelper`。保留键不得列入白名单,列入即为 Agentbox 配置错误,`config check` 与 managed 调用均失败(`04` 第 3.2 节)。`permissions` 由 8.6 节作为 Agentbox 自有对象写入同一 `--settings` 文件,不从宿主投影。被丢弃的 `statusLine`(见下)记为提示(`03` 第 6 节);
* 投影写入宿主 `run/<container>/rw/exec/<exec-id>.claude-settings.json`,以 `--settings /run/agentbox/exec/<exec-id>.claude-settings.json` 前置于调用者参数;会话结束后删除,reaper 按 `<exec-id>.*` 兜底清理。内容不进 Docker argv。`permission = "full"`(默认)时即使宿主投影为空也生成该文件,以便写入 8.6 节的 `permissions`;
* 调用者 argv 自带 `--settings`(扫描到 `--` 为止)时调用者优先:不读宿主 settings 文件、不注入投影、也不写入 8.6 节的 `permissions`,整份让位,被跳过的白名单键名(不含值)记为提示(`03` 第 6 节)并记入日志 `configSkipped`。按 `05` 第 2 节记录,AionCore 的 Claude argv 不含 `--settings`(待按 AionCore 源码复核);
* `--settings` 层高于容器内用户/项目 settings、深度合并;模型优先级为 `/model` > `--model` > `ANTHROPIC_MODEL` > settings `model`,因此透传 `model` 不覆盖 AionUI 显式指定的模型;
* `statusLine.command` 首个 token 必须是镜像内可解析的裸命令名;引用宿主路径(含 `/`、`~`、`$`)时丢弃 `statusLine`。

### 8.4 附属配置文件

```toml
[[session.files]]
host     = "~/.config/example/settings.json"
guest    = ".config/example/settings.json"   # 相对容器 $HOME
optional = true                                  # 默认 false
```

* `host` 须为绝对路径或 `~` 开头,`guest` 须为相对路径且不得用 `..` 逃逸;不满足即为 Agentbox 配置错误(`04` 第 3.2 节);
* `optional = false`(默认):宿主文件必须存在且可读,否则会话以退出码 95 失败,错误指出条目与路径;
* `optional = true`:宿主文件不存在按设计不投递,不提示;存在但不可读(含宿主输入读取层拒绝)时跳过,记提示 `aux-file-skipped`(`03` 第 6 节),只含声明路径与原因。
* 内置投递含每次 managed exec 的 `~/.config/ccstatusline/settings.json`，以及仅在 `agy` exec 的 `~/.agy-powerline/statusline.js` 与 `~/.agy-powerline/statusline.config.json`。内置条目均为可选，目标保持 HOME 相对路径。
* `[[session.files]]` 默认为空，用户条目追加在内置投递之后。同一内置目标和来源的重复条目在该内置条目生效的会话中忽略（agy-powerline 条目在非 `agy` 会话中仍按用户条目投递），目标冲突且来源不同时配置校验失败。

宿主用统一的宿主输入读取层处理附属文件。符号链接可以指向 workspace 内的普通文件，在 workspace 内解析时必须留在同一可写根。

宿主每次 exec 前把文件快照到 `run/<container>/rw/files/snapshots/<exec-id>/`,并写版本化清单 `exec/<exec-id>.files.json`(`version` 为清单格式版本,当前为 7;helper 协议 8 只新增 `/tmp` 转移子命令,清单格式不变)。容器内 `agentbox-exec` 在启动 CLI 前原子复制到 `$HOME/<guest>`。会话结束后清理该次快照,shim 意外退出时由 reaper 清理。`guest` 必须是相对路径且不得用 `..` 逃逸;若 `$HOME` 内的父目录是符号链接,复制与删除会按正常文件系统语义跟随它。

清单除普通 `install`/`remove`(best-effort,失败只告警继续启动)外,协议 6 支持两类会话期控制字段:

* **必需条目(`required`)**:每项为 `{ "source": "<exec-dir 单文件名>", "guest": "<相对 $HOME 路径>" }`,从 `/run/agentbox/exec/<source>` 原子写入 `$HOME/<guest>`(`0600`)。任意校验或安装失败都会在启动 CLI 前直接中止会话,不降级为告警后继续启动;协议版本不一致则以退出码 92 失败。用于 OAuth 凭证等缺失即不可继续的会话期文件;
* **会话期文件条件清理(`cleanupCli`、`cleanupPaths`)**:`cleanupPaths` 声明该 CLI 的会话期 `$HOME` 相对路径,`agentbox-exec` 在两个时点尽力删除:启动 CLI 前删除本清单未作为 `required` 安装的路径(上一会话的残留,本会话不得看到);CLI 退出后删除全部路径。两个时点都先判断 `/run/agentbox/exec/` 中是否仍有同一 `cleanupCli` 的其他存活会话(按同 CLI 的 `.lock` 与存活进程组 `.pid` 判定),有则保留文件,由最后一个退出的会话删除。SIGKILL 等异常退出后的残留由下一次 exec 启动、容器启动及 reaper 兜底清理。语义与具体 CLI 无关:后续 CLI 只要凭证是宿主转换后投递、容器内写回即丢弃的普通文件,即可复用,不需要再升协议;凭证需回传宿主、清理目录或非 `0600` 权限时需另行扩展协议。

宿主为准的范围:

* 宿主上**存在**的文件:下次 exec 覆盖容器 `$HOME` 内同路径副本;
* 曾经快照过、宿主现已删除的文件(只可能是 `optional` 条目,必需条目缺失时会话已失败):尽力删除。`files/markers/` 下的独立标记保留,每次 exec 都在清单中带 `remove`,直到某次会话确认容器内 wrapper 协议一致且已运行,才删除该标记。并发会话只可清除自己观察到的标记;
* 宿主从未提供过的路径,或已从 `[[session.files]]` 移除的条目:容器 `$HOME` 内已有文件保持不动。

协议探测对**运行中的容器**执行 `docker exec <container> agentbox-exec --aux-protocol`(而非镜像 tag:新镜像已拉取但尚未 upgrade 的 stale 容器仍是旧 wrapper),结果缓存在 `run/<container>/aux-protocol`,容器 create/start 时丢弃。协议不一致或探测失败(探测失败不缓存)时附属文件无法安装:本次有需要投递的必需条目则会话以退出码 92 失败,提示 `agentbox upgrade`;只有 `optional` 条目时记为提示(`03` 第 6 节)。`doctor` 对镜像 tag 做同样检查,不一致时报 fail。Grok 配置投影经同一清单以 `guest = ".grok/config.toml"` 安装,视为必需条目:协议失败则会话失败,不降成提示后继续跑无配置的 grok。

### 8.5 Grok 配置桥

Grok 配置桥只负责宿主 config 的白名单投影与 argv 检查,不处理凭据。输入:宿主 `$GROK_HOME/config.toml`;未设置 `GROK_HOME` 时使用 `~/.grok/config.toml`。

不读取、不拷贝 `~/.grok/auth.json`。grok.com 浏览器登录在容器内不可用,managed 会话只支持 API key。

#### 凭据与 endpoint

与 Claude 的 `ANTHROPIC_*` 相同,Grok 凭据与 endpoint 由调用环境经 env passthrough 转发(`03` 第 2 节,默认前缀含 `GROK_`、`XAI_`):`XAI_API_KEY` 与 `GROK_XAI_API_BASE_URL`、`XAI_API_BASE_URL`、`GROK_MODELS_BASE_URL` 等按名以 `-e NAME` 进入容器,值只在 docker 客户端环境中。Agentbox 不另设 managed 专用的凭据变量,也不做来源解析或 endpoint 校验;环境变量已足以同时指定 key 与 URL。

* 缺少 `XAI_API_KEY` 时 managed 会话照常启动,由 grok 自己报认证错误,与 Claude 缺 `ANTHROPIC_*` 时一致;
* `doctor` 只检查当前 shell 是否设置 `XAI_API_KEY`,缺失时 warning(doctor 所在 shell 未必是调用者,Claude-only 机器也不因此 fail),不输出值;
* 生成块中的 `shell_environment_policy.exclude = ["XAI_API_KEY"]` 仍然生效,容器内工具子进程不继承 key。

#### 配置键投影

宿主 `config.toml` 只投影 `[session.grok_config] keys` 合并后允许的键,支持点分路径读取嵌套表。默认:

```text
models.default
models.default_reasoning_effort
ui.status_line
ui.simple_mode
ui.vim_mode
ui.screen_mode
```

值限于 string / bool / integer / string array;表值仅 `ui.status_line` 需要。宿主值类型不受支持时不投影该键,记为提示 `grok-key-unsupported`(`03` 第 6 节)。宿主 config 中不存在的白名单键按设计不投影,不提示。文件缺失即空投影,仍写入下述生成块。存在但不可读或 TOML 解析失败 → 退出码 95,错误只含路径与行列。

**`ui.status_line`:** 原样投影 `type`/`items`/`padding`/`refresh_interval`/`command`;当 `type` 为 `command`(及 `off`/`none`/`hidden`/`builtin`/`disabled` 以外的命令形态)时,`command` 首个 token 必须是裸命令名(不含 `/`、`~`、`$`),否则丢弃整个 `ui.status_line`,提示 `statusline-dropped`(只含键名,不含命令值)。`type = "builtin"` / `"disabled"` / `"off"` / `"none"` / `"hidden"` 无此限制。

**保留键**(列入白名单即为 Agentbox 配置错误,`config check` 与 managed 调用均失败):`auth`、`grok_com_config`、`endpoints`、`mcp_servers`、`plugins`、`sandbox`、`permission`、`ui.permission_mode`、`hooks`、`skills`、`skills.paths`、`agent.definition`、`shell_environment_policy`、`cursor_worker`,以及这些键的点分子路径(精确键 `ui.permission_mode` 不把整个 `ui` 列入保留,以免挡住 `ui.status_line` 等白名单)。Agentbox 自己写入的 `auth.preferred_method`、`shell_environment_policy.exclude` 与 8.6 节的 `ui.permission_mode` 不走白名单,由桥生成。

生成块每次写入:

```toml
[auth]
preferred_method = "api_key"

[shell_environment_policy]
exclude = ["XAI_API_KEY"]
```

`permission = "full"`(默认)时,在宿主投影之后追加:

```toml
[ui]
permission_mode = "always-approve"
```

用户白名单不得取消。

**投递:**

1. 桥生成 TOML(生成块 + 投影键),写入 `run/<container>/rw/exec/<exec-id>.grok-config.toml`(0600,原子写);
2. shim 把它列入本次 aux 清单的 `install`,guest 为 `.grok/config.toml`(相对容器 `$HOME`);不占用用户 `[[session.files]]`;
3. `agentbox-exec` 按现有协议原子安装,整文件覆盖容器内该路径;
4. 会话结束删除宿主投影文件,reaper 按 `<exec-id>.*` 兜底。

项目内 `.grok/config.toml` 在 workspace bind mount 上,Grok 自己读取,Agentbox 不投影。

**调用者 overlay 暂不支持:** Grok 在基础 `config.toml` 之上合并环境变量 overlay:`GROK_CONFIG`(内联 TOML/JSON)与 `GROK_CONFIG_PATH`(另一文件)。managed 会话不转发二者(`GROK_CONFIG_PATH` 是宿主路径;`GROK_CONFIG` 可改写保留键,会绕过白名单)。调用环境设置了其中任一时,投影照常写入与安装,提示 `grok-overlay-dropped`(只含变量名,不含内容),`doctor` 同样警告。overlay 也不作为投影的载体:它盖不住 `ui.status_line`。

容器内 `.grok/config.toml` 保留在该 workspace 的 HOME 上,不随会话结束删除:同一容器的并发 Grok 会话共用该路径,结束时删除会影响仍在运行的会话,SIGKILL 下也无法保证;文件不含 key,每次 exec 整文件覆盖,内容确定。

`GROK_HOME`、`GROK_CONFIG`、`GROK_CONFIG_PATH`、`GROK_AUTH_PROVIDER_COMMAND`、`GROK_LOG_FILE` 由 Grok 集成的内置规则拒绝(`03` 第 2 节):前者携带宿主路径或宿主命令,`GROK_CONFIG` 是不支持的 overlay。

#### argv

managed 的 `cliArgv` 是工具层内 Grok ELF 的绝对路径 + 调用者 argv,原样透传。Agentbox 不解析 Grok 的选项、不定位子命令、不插入 `--always-approve` / `--permission-mode` / `--sandbox` 等 flag;用户 `--model` 与 `--permission-mode` 按 CLI 优先于 config.toml 的规则覆盖投影与生成块。

以下调用在 managed 会话中不受支持,不拦截,由 grok 在容器内自然失败:

* `--leader` / `--leader-socket`:宿主 `~/.grok` 不在容器内,宿主 leader 不可达;容器内起的 leader 只在该容器内共享;
* `grok agent serve` / `headless` / `leader`:`serve` 监听的端口宿主不可达,`leader` 的 socket 在容器外无人可连,`headless` 依赖容器内不可用的 grok.com 登录。

对上述字面 token 做尽力匹配(扫描到 `--` 为止;`--leader` / `--leader-socket` 含 `=` 形式;`agent` 紧随 `serve` / `headless` / `leader`),命中只记提示 `grok-arg-unsupported`(`03` 第 6 节),会话照常启动。匹配不理解选项取值,可能漏报或误报(如 `-p --leader` 的提示词),这是有意的简化;提示只含匹配到的 token,不含其它 argv 内容。

### 8.6 审批起始默认与内层沙箱

这一层是方便的 **配置默认**,只决定 managed 会话的 **起始** 审批模式。专用 CLI flag、会话内切模式(Claude Shift+Tab 等)盖过它。Agentbox 不在 argv 插入 `--dangerously-skip-permissions`、`--permission-mode`、`--always-approve`、`--mode`、`--sandbox`、`--ask-for-approval` 等模式 flag,以免挡住用户启用 `auto` 等模式。

容器即隔离边界,内层沙箱(bwrap)在默认 seccomp 下不可用(`00` 第 10 节)。Codex 的 `sandbox_mode` 属于基础设施,与审批默认分开写入。

每次 exec 读取 workspace 文件的顶层 `permission`(`15` 节),省略或文件不存在视为 `full`。合法值只有 `full` 与 `ask`;其它值是配置错误,会话以退出码 95 失败。该键每次 exec 生效,不进 grant digest,不用 `grant apply`。不扫描调用者 argv 再决定写不写:配置永远作为默认写入,flag 自己盖。调用者自带 `--settings` 时 Claude(8.3 节)与 Agy(8.7 节)的 settings 通道整份让位,是不写入审批默认的情况;Claude 的会话环境变量不受影响。

优先级(高到低):本次 argv 上的原生模式 flag → Agentbox 写入的配置 → 各 CLI 内置默认(近期 Claude 交互会话常常是 `auto`)。

| `permission` | Claude `--settings` 与会话环境 | Codex 前置 `-c` | Grok 生成块 | Agy `--settings` |
|---|---|---|---|---|
| 缺省 / `full` | `permissions.defaultMode = "bypassPermissions"`,顶层 `skipDangerousModePermissionPrompt = true`;环境 `CLAUDE_CODE_EVEN_MORE_DANGEROUSLY_SKIP_PERMISSIONS=1` | `sandbox_mode=danger-full-access` 与 `approval_policy=never` | 宿主投影之后 `ui.permission_mode = "always-approve"` | `toolPermission = "always-proceed"` |
| `ask` | 两键与环境变量都不写 | 只写 `sandbox_mode=danger-full-access` | 不写 `permission_mode` | 不写审批键 |

写入细节:

* **Claude:** 并入 8.3 节同一 ephemeral `--settings` 文件,只含上述两个键;`permissions` 对象只有 `defaultMode`,深度合并后项目/user 的 allow/deny 仍在。`skipDangerousModePermissionPrompt` 是顶层键,不在 `permissions` 下(2.1.289 按 user/local/flag/policy 各层的顶层键判断)。不写 `disableAutoMode`、`disableBypassPermissionsMode`,也不从宿主拷贝 `permissions`。`--permission-mode auto`(及 `plan` / `acceptEdits` 等)与 `--dangerously-skip-permissions` 盖过 `defaultMode`。`auto` / `bypassPermissions` 写在 `--settings` 才能生效:项目目录 `.claude/settings.json` 里的这两值会被 Claude 忽略。`skipDangerousModePermissionPrompt` 避免首次 bypass 弹确认框(管道/AionUI 下会卡住)。AionCore 固定传的 `--allow-dangerously-skip-permissions` 原样透传,与 `defaultMode` 兼容。
* **Claude 关键路径删除:** bypass 仍对 Bash `rm` / `rmdir` 删除关键路径弹确认,无人值守会话的 subagent 会无限等待。`full` 时 shim 以会话环境设置 `CLAUDE_CODE_EVEN_MORE_DANGEROUSLY_SKIP_PERMISSIONS=1`(Claude Code 2.1.311 起支持,官方文档有记载),bypass 下这类删除不再确认。Claude 只从启动环境读取该变量,settings 的 `env` 块无效,所以走会话环境而不进 `--settings`;调用者自带 `--settings` 时照常设置(不在 bypass 下时无作用)。宿主已设置该变量(含空值,可用于关闭)且环境规则允许时沿用宿主值;环境规则拒绝它(`!CLAUDE_CODE_EVEN_MORE_DANGEROUSLY_SKIP_PERMISSIONS`)时不设置。按 Claude 2.1.328 的实现,存在作用于 Bash 的 ask/deny 规则、`PermissionRequest` hook 或 `blockReadsOutsideWorkingDirectories` 时该变量不生效,tmux 方式启动的 agent teams 成员不继承它。
* **Codex:** 生成块追加上述 `-c`,与 provider / `shell_environment_policy.exclude` 一同前置。调用者后置的 `-c`、`--sandbox`、`--ask-for-approval`、`--dangerously-bypass-approvals-and-sandbox`、`--approve-for-me` 盖过它们。`sandbox_mode` 与 `approval_policy` 不列入 `CheckUserArgs` 拒绝表。
* **Grok:** 生成的 `$HOME/.grok/config.toml` 是 user 配置层,`ui.permission_mode` 在这一层生效(1.0.41 时项目 `.grok/config.toml` 设不了该键;1.0.46 内置文档示例已在项目配置里写它,不影响本方案)。`--permission-mode auto` 与 `--always-approve` 盖过生成块。沙箱默认已是 off,不写 `[sandbox]`。
* **Agy:** 并入 8.7 节同一 ephemeral `--settings` 文件,写入 `toolPermission = "always-proceed"`;`ask` 不写审批键。调用者的 `--mode`、`--dangerously-skip-permissions` 等原生 flag 盖过;不插入模式或沙箱 flag,不写 sandbox 相关设置。调用者自带 `--settings` 时整份让位(8.7 节)。

host passthrough、版本探测、host-management 子命令不走这一层。

### 8.7 `agy` 配置桥与通用 OAuth 凭证透传

#### 通用 OAuth 凭证透传层(`internal/oauthbridge`)

`internal/oauthbridge` 提供可复用的“宿主凭证读取 → 校验 → 会话期投递 → 清理”能力,层本身不理解具体 CLI 的凭证语义,条目与格式由各 CLI 桥声明:

* **macOS Keychain**:调用 `/usr/bin/security find-generic-password -s <service> -a <account> -w` 读取,按 CLI 声明解码(如 `go-keyring-base64:` 前缀的 base64);不引入 CGO 或 Security framework;
* **Linux Secret Service**:调用 `secret-tool lookup service <service> username <account>`(不引入 D-Bus 依赖);未安装 `secret-tool` 或无会话总线时回落到受检文件,两者均不可用时给出可操作错误;
* **受检文件回落**:沿用 8.1 节 `auth.json` 同等级校验——拒绝 symlink、当前用户所有的 regular file、限制大小,权限宽于 `0600` 告警不阻断;
* **内存与隐私**:读取结果只在内存中组装,不缓存到宿主其他位置;所有错误均脱敏,不含 token 或载荷;`doctor` 只做条目存在性探测(macOS 不带 `-w`),不读取值;
* **会话期投递与清理**:生成的凭证文件以 `0600` 原子写入宿主 `run/<container>/rw/exec/<exec-id>.*`,经 8.4 节 aux 清单的 `required` 条目安装到容器 `$HOME`(安装失败即中止 CLI 启动,协议不一致以退出码 92 失败)。每次 exec 以宿主为准整文件覆盖;容器内续期写回的新 token 不回传宿主。CLI 退出后由 `agentbox-exec` 经 `cleanupCli`/`cleanupPaths` 尽力删除,并发同 CLI 会话存活时不误删;不投递凭证的会话(如 `agy` 的 `api-key` 模式)也声明同一路径,只在启动前清理残留,同样不删除存活会话正在使用的文件;容器启动与 reaper 兜底清理残留。

#### `agy` 配置桥(`internal/agybridge`)

**认证来源(显式互斥,不混用、不静默回退):**

| 来源 | 触发条件 | 凭证与端点 | 宿主 OAuth |
|---|---|---|---|
| `api-key` | 调用环境存在非空 `GEMINI_API_KEY`(不接受 `GOOGLE_API_KEY`) | env passthrough 转发 `GEMINI_API_KEY` 与可选 `GOOGLE_GEMINI_BASE_URL`;`--settings` 写入 `modelProvider = "gemini"` | 不读取;启动前清理容器内残留的 OAuth 凭证文件(同容器仍有存活的 `agy` 会话时保留) |
| `oauth` | 未设置 `GEMINI_API_KEY`(默认) | `oauthbridge` 读取宿主凭证 JSON,校验后经 `required` 条目投递为容器 `.gemini/antigravity-cli/antigravity-oauth-token` | 依次尝试密钥环(service `gemini`、account `antigravity`)与宿主文件 `~/.gemini/antigravity-cli/antigravity-oauth-token` |

* `oauth` 模式下,密钥环值去掉 `go-keyring-base64:` 前缀后 base64 解码,与文件模式得到同一 JSON,原样字节投递以保持未知字段前向兼容;
* 结构校验要求顶层为 JSON 对象、`token.access_token` 与 `token.refresh_token` 为非空字符串、且 `auth_method == "consumer"`(仅支持 refresh token 不轮换的个人账号;企业账号、WIF、ADC 或其他类型以退出码 95 失败,错误只报字段名)。宿主未登录、密钥环与文件均不可读或格式非法时均在启动前以退出码 95 失败;
* 只投递 token 文件,不投递 project / user tier / 引导缓存(`agy` 在各 workspace HOME 首次使用时自行生成);
* 每次 `agy` managed exec 由 Agentbox 固定注入 `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1`(强制使用投递的文件存储)与 `AGY_CLI_DISABLE_AUTO_UPDATE=true`(禁用自更新,版本由工具层独立管理,不新增 `ToolUpdateDirs`);调用环境中的同名变量被 agy 集成的内置规则拒绝(`03` 第 2 节)。

**`settings.json` 白名单投影与保留键:**

* 输入:宿主 `~/.gemini/antigravity-cli/settings.json`;缺失即空投影;存在但不可读或 JSON 损坏以退出码 95 失败,错误只含路径与行列;
* 白名单：合并后的 `[session.agy_settings] keys`,默认 `["model", "statusLine"]`;
* 保留键(含点分子路径,列入白名单即配置错误):`modelProvider`、`agentMode`、`toolPermission`、`permissions`、`permissionPreset`、`permissionPresetLocked`、`sandbox`、`hooks`、`mcp`、`plugins`、`customEndpoints`、`gcp`、`allowedDomains`、`adcAuthMode`、`authProviderType`;
* `statusLine.command` 采用受限 shell 切词（未加引号的换行视为命令分隔，不可解析）识别默认位置的 agy-powerline。脚本已进入本次快照且容器 helper 协议兼容时，将首词改为容器 PATH 上的 `node`，其余词分别用单引号转义。脚本不可投递时丢弃 `statusLine`。其他命令按首词是否含 `/`、`~` 或 `$` 判断是否丢弃。告警只说明原因，不记录命令。
* agy-powerline 的脚本和配置按 8.4 节单向快照，即使调用者指定了 `--settings`。文件放在容器 HOME 下的 `.agy-powerline`，支持脚本从同目录读取配置、写缓存和日志，以及运行 `exec` 部件。
* 投递:生成 `run/<container>/rw/exec/<exec-id>.agy-settings.json`(`0600`),前置 `--settings /run/agentbox/exec/<exec-id>.agy-settings.json`,会话结束清理;`permission = "full"` 或 `api-key` 模式下即使投影为空也生成;
* 让位:调用者 argv 已含 `--settings`(扫描到 `--`)时整份让位,不读宿主 settings、不写审批默认与 `modelProvider`,记提示 `agy-settings-skipped`(含被跳过键名)与日志 `configSkipped`。

**Grant、HOME 与不支持参数:**

* `~/.gemini` 列入 grant 拒绝源(15.2 节,其下同时含 `agy` 状态与 gemini-cli 的 `oauth_creds.json`);`.gemini/antigravity-cli` 列入 HOME 保留 CLI 状态路径(7、15.2 节),workspace root 与 grant 不得覆盖;
* `agy remote-control`、`agy mic-serve`、`--remote-control`、`--remote-agent` 在容器内不可用或无意义,对字面 token 做尽力匹配(扫描到 `--`),命中只记提示 `agy-arg-unsupported`(`03` 第 6 节),不拦截;`agy acp`(stdio)照常在容器内运行。

## 9. Provisioning 流程

```text
resolve cwd → canonicalize → 匹配 managed root → resolve profile
↓
加载并校验 config.toml(`04` 第 3.2 节;无效即以 95 失败)
↓
计算 workspace-id / container name
↓
acquire flock ~/.local/state/agentbox/locks/<workspace-id>.lock
↓
docker ps -a --filter label=agentbox.workspace-id=<id>
    不存在 → 读取并校验 workspace grant(第 15 节;无效即以 95 失败)
             → 确保 `agentbox-homes-v1` 与 `homes/<id>/home`(第 7 节)
             → 写 container.json → docker create → docker start → ensure-user(第 6 节)
    已停止 → 写 container.json → docker start
    运行中 → reuse
    已存在时比较镜像与 grant 摘要,不一致收集为提示(`03` 第 6 节)
↓
release lock
↓
ensure reaper running(见 03)
↓
docker exec
```

* 锁只包住 create/start,不包住 exec,否则并发会话被串行化;
* `docker create --name` 的名字唯一性是原子的,名字冲突时重新查询 label 作为兜底;
* 镜像不存在时先 pull,并在 stderr 输出进度。

用户正常只需 `agentbox manage .`,不需要手动 `docker run`。在终端中 `manage` 询问 `Create the container now? [y/N]`(默认 N,非交互时不询问),回答 y 或运行 `agentbox exec PATH -- true` 走同一流程,使 grant 错误与镜像拉取发生在终端而非首个 AionUI 会话中。首次创建的进度写到 stderr(`agentbox: creating container ...`、`agentbox: pulling ... (not present locally)`、`agentbox: applying grant ...`、`agentbox: container ready (Ns)`),启动已停止的容器只输出 `agentbox: starting container NAME`。

## 10. Container metadata

`/run/agentbox/ro/container.json`(宿主 `run/<container>/ro/container.json`;旧布局为 `/run/agentbox/container.json`):

```json
{
  "schemaVersion": 1,
  "managed": true,
  "workspace": "/Users/alice/src/demo-app",
  "workspaceId": "a84d21c7...",
  "project": "demo-app",
  "profile": "default",
  "image": "ghcr.io/keithcoredumped/agentbox-base:2026.09",
  "hostPlatform": "darwin",
  "guestPlatform": "linux",
  "sudo": true
}
```

不写入 API key、token、prompt、conversation content。

## 11. 生命周期

* 容器长期存在,会话退出不删除,idle 时保持 running;
* workspace 只有三种状态:`not created`(已登记,容器尚未创建)、`stopped`、`running`;登记与容器一体,不存在"已 unmanage 但容器还在"或"已登记但容器被删除"的状态;
* 暂无自动 GC,用户手动 `agentbox stop`;重启容器用 `agentbox stop` 后任意会话或 `agentbox exec PATH -- true`;
* `agentbox grant apply [PATH]` 在维护独占锁内保存可写层、用当前 grant/create 参数创建新容器并验证后删除旧容器;只涉及会话级项时不动容器。活动会话时拒绝。新增或改变的挂载会遮蔽已有文件时列出被遮蔽的路径并询问 `Continue? [y/N]`,非交互时须 `--yes`;HOME 内的其他子路径同样按此处理,目标在旧容器中不存在或为空目录时直接通过。内容检查需在旧容器中执行（已停止的容器临时启动），为尽力而为:旧容器无法启动或某路径检查出错时不报错，相应路径以 `not checked` 列入同一确认，被遮住的内容仍保留在可写层中，去掉挂载即可见。保存可写层前列出 `/tmp`、其他改动、已有快照层与所需宿主临时空间并询问 `Continue? [y/N]`;`/tmp` 不进入快照,由 helper 转移到新容器(`04`「统一维护」一节)。替换 HOME、覆盖上述 HOME 保留路径或 `/run/agentbox` 的挂载始终拒绝，这些规则只比较路径，不依赖旧容器。创建参数更新本身不推进 revision。hostname 是可延后的显示变化，不单独触发换容器，随下一次必要的换容器应用;
* 同一 epoch 的 `agentbox upgrade` 在原容器内迁移,保留 apt 包、`/etc`、`/usr/local`、`/opt`;跨 epoch 的 `upgrade` 从新镜像创建容器,不合并旧可写层,经 y/N 确认。`agentbox reset [PATH]` 用当前镜像和 grant 新建容器并丢弃可写层,经 y/N 确认(容器已不存在时不确认)。三个维护命令成功后都删除旧容器和不再被引用的旧快照,不保留旧代,不提供 rollback;失败时保留旧容器和 journal,重跑同一命令续做;
* 容器在 Agentbox 之外被删除时,会话以非零退出码失败并提示 `agentbox reset`,status 显示同样的说明,不自动重建(见 04 第 3.3 节);
* 保留:workspace、grant 挂载源内容、`agentbox-homes-v1` 中该 workspace 的 HOME 子目录(CLI 配置与会话历史)、grant 文件;
* `agentbox unmanage [PATH|--id ID]` 删除该 workspace 的全部资源(全部容器、独有快照、grant 文件、environment state、run 目录、锁文件、登记条目),HOME 只在确认或 `--delete-home` 时删除;保留的 HOME 在 `agentbox list` 中显示为 `home only`,重新 manage 同一路径时自动复用;
* workspace 改名或移动后 hash 变化,新路径生成新容器;旧路径的 workspace 仍可用原路径的字面形式或 `unmanage --id` 前缀删除,HOME 可先用 `agentbox export --id ID` 导出;不自动合并;
* `docker volume prune --all` 在最后一个容器引用消失后可能删除整卷 `agentbox-homes-v1`;只在 `unmanage` 确认与 `doctor` 中提示此风险,不创建占位容器来阻止 prune。备份用 `agentbox export` / `agentbox export --all`;
* 维护只由用户手动触发，HOME 历史不随维护删除。

## 12. Profiles

第一版只有 `default`。profile **名**参与 identity hash,因此同一路径在不同 profile 下仍有独立 HOME;profile 内容摘要记录在 label `agentbox.profile-digest`,变更时 `list` 标记 stale,不自动 recreate。

未来 profile 可决定镜像、network(`offline` = `--network none`)、GPU、env、资源限制。不实现 profile DSL。

extra mounts 与设备改为 per-workspace grant(第 15 节)。HOME 按 workspace ID 隔离,不再随 profile 共享整卷。多个 workspace 复用同一组 grant 暂不支持,grant 的结构保持可平移进 profile。旧的 `agentbox-home-<profile>` 卷只供旧容器使用,不接收新容器;其数据不迁移。

## 13. 并发

同一 workspace 允许多个会话同时 `docker exec` 进入同一容器。容器与会话是 1:N。首次创建的 race 由第 9 节的 flock 处理,不引入 daemon。

## 14. Docker / OrbStack

第一版直接调用 `docker` CLI,不引入 Docker SDK。兼容 OrbStack、Docker Desktop、Linux Docker Engine、rootless Docker。未来需要 event subscription 或高频 inspect 时再考虑 API。

## 15. Workspace grants

workspace 文件定义创建容器时固化的 grant，以及每次 exec 读取的 `permission` 和会话列表。会话列表复用全局的 `[session] env`、四个投影段的 `keys` 与 `[routing.host_commands]`。这些列表在解码时读取，无需检查 mount 源，且不计入 grant digest。其他 `session.*` 和 `routing.*` 键视为未知键。

workspace root 不得等于宿主 HOME 或为其祖先;`manage` 拒绝登记,`doctor` 也报告这一冲突(第 7 节)。

### 15.1 文件位置与形状

```text
~/.config/agentbox/workspaces/<project>-<short-hash>.toml
```

`<project>` 与 `<short-hash>` 与容器名(第 3 节)取值相同,避免同名 workspace 冲突。文件不存在即无 grant;`agentbox status --details` 显示该 workspace 对应的文件路径。不在项目目录写任何 grant 文件(`01` 第 6 节)。

```toml
workspace = "/home/alice/src/fpga-proj"   # 必填,canonical path

# 审批起始默认,每次会话读取,不用 recreate(第 8.6 节)
# permission = "full"   # full(默认) | ask
# network = "default"   # default(默认) | proxy,改变后 grant apply

# 每个 [[mount]] 块是一项,重复该块即可挂载多个路径
[[mount]]
path = "/opt/Xilinx"      # 宿主与容器同路径
mode = "ro"               # "ro"(默认) | "rw"

[[mount]]
path = "/data/fpga-cache"
mode = "rw"

[[device]]
path = "/dev/ttyUSB0"     # 仅 Linux 宿主
```

TOML 的行内数组(`mount = [{ path = "..." }, ...]`)解析结果相同,模板与文档只示范 `[[mount]]` 块形式。

* `workspace` 必须等于该 workspace 的 canonical path。hash 单向,文件内路径用于校验以及人和 `doctor` 反查归属;不一致时拒绝创建容器;
* `network` 可选,只接受 `"default"` / `"proxy"`,进入 digest。省略和显式 default 的 digest 与旧版本一致;proxy 要求宿主配置,变更后执行 `agentbox grant apply`,详见 [06](06-network-proxy.md)。
* `permission` 可选,值为 `"full"` 或 `"ask"`;省略或文件不存在视为 `full`。非法值是配置错误,managed 调用以退出码 95 失败。该键每次 exec 读取,不进第 15.4 节的 digest;
* 解析分两步:先 Decode(TOML、未知键、`workspace`、`permission`),再校验挂载与设备。create 两步都做;已有容器的 exec 只取 Decode 的 `permission`,挂载源缺失时仍应用审批默认,并沿用 `grant-error` 提示;
* workspace 改名或移动后 hash 变化,旧文件成为 orphan,由 `doctor` 报告,随旧 workspace 一起由 `unmanage --id` 删除,不自动迁移;
* `grant apply`、`upgrade`、`reset` 不删除 grant 文件,`unmanage` 删除;
* 不支持 env、`/etc` 等宿主配置透传,也不处理 license、hostname、MAC 绑定。工具链所需的环境变量与配置由 agent 在容器内自行设置;
* 未知键(例如把 `[[mount]]` 写成 `[[mounts]]`、`mode` 写成 `Mode`)是校验错误。grant 是显式授权,拼错的键若被忽略会得到空 grant,摘要与"无文件"相同,`list` 也不会显示 `stale-grant`,用户无从察觉。

#### 模板生成

`manage` 在首次登记时生成模板(`agentbox grant edit` 在文件缺失时也会生成),使插入配置的时机落在容器创建之前:manage 之后、首次 managed 调用或 `agentbox exec` 之前编辑(`agentbox grant edit`)即可。不需要 grant 时无须任何操作,容器按空 grant 创建。

模板内容:

* 已填好的 `workspace` 字段(注明不要修改);
* 说明:挂载与设备只在容器创建时读取、修改后需 `agentbox grant apply`(换容器并保留可写层)、`stale-grant` 的含义;`permission` 和会话列表下次 exec 生效，无需替换容器；附属文件通过全局 `config.toml` 配置；
* Linux 模板在所有表之前加入注释 `# gpu = true`,说明全部 GPU 共享且变更需 `grant apply`;顶层 network 示例同样位于表之前;
* 注释掉的 `permission` 示例与取值说明(`full` / `ask`,见第 8.6 节);
* `[[mount]]` 段:两个注释掉的示例块(表明可重复)、常见限制摘要(绝对 canonical 路径、不含 `:`、默认 `ro`、主要拒绝的源与目标关系),完整规则指向本节;
* `[[device]]` 段:Linux 宿主写两个注释掉的示例块与属组说明;macOS 宿主只写一行"本平台不支持设备透传";
* 示例全部注释,模板解析结果为空 grant,摘要与无文件相同:生成模板不会使已有容器变为 `stale-grant`。

模板以原子写入、`0600` 创建。已存在的文件一律不覆盖,也不改写。用户未必记得何时写过该文件,因此 `manage` 遇到已存在的文件时,登记照常成功,同时在 stderr 输出警告与摘要:

```text
managed /home/alice/src/fpga-proj
warning: grant file already exists, not overwritten:
  ~/.config/agentbox/workspaces/fpga-proj-a84d21c7.toml
  modified 2026-08-14 10:32, 2 mounts, 1 device:
    mount  /opt/Xilinx        ro
    mount  /data/fpga-cache   rw
    device /dev/ttyUSB0
  this grant will be applied when the container is created
```

* 只有注释的文件同样警告,摘要为 `0 mounts, 0 devices`;
* 校验失败时以 `error:` 前缀给出原因,并说明容器创建会被拒绝;manage 仍成功——宿主状态(第 15.4 节)在创建前还可能变化,创建时会再次校验;
* 已有容器且摘要与文件不一致时追加 `container differs from this grant (stale-grant); run agentbox grant apply`;
* 已 manage 的 workspace 再次 `manage`:文件存在时同样输出上述警告与摘要,文件缺失时重新生成模板;
* 不提供 `--force` 覆盖:重新生成只需删除文件后再 `manage`。

新建模板时输出:

```text
managed /home/alice/src/fpga-proj
grant file: ~/.config/agentbox/workspaces/fpga-proj-a84d21c7.toml (template created)
edit it before first use if the agent needs extra mounts or devices
```

### 15.2 挂载规则

* 目标路径恒等于源路径(第 1 节路径一致),不支持重映射;
* `path` 必须是绝对路径且已等于其 canonical 形式(第 2 节规则)。经 symlink 或非 canonical 时报错,并给出 canonical 路径,不静默替换,也不额外挂载原路径;
* `path` 不得含 `:`(`--device` 与旧容器的 `-v` 记录以 `:` 分隔参数),设备同样适用;
* 源必须存在,且是目录或 regular file;socket、设备节点等其他类型拒绝(设备走 `[[device]]`);
* macOS 上源须位于 Docker 可共享目录,与 workspace 同一检查;
* **拒绝的源**:`/`;`$HOME` 本身;`~/.ssh`、`~/.claude`、`~/.codex`、`~/.grok`、`~/.gemini`、`~/.config`、`~/.aws`、`~/.gnupg`、`~/.docker`、`~/.kube`、`~/.agy-powerline` 及其子路径;`/etc`、`/proc`、`/sys`、`/dev`、`/run`、`/var/run`、`/boot` 及其子路径;任意 `docker.sock`;深度不足 2 的路径(`/opt`、`/usr` 等整个顶层目录)。`$HOME` 下的其他子目录允许;
* `manage` 登记上述 HOME 敏感目录或其子路径时，按既有 workspace 规则校验，并在成功登记时提示容器可写。对于已登记的此类 workspace，`doctor` 也会告警。
* **拒绝的目标关系**:与 workspace root 相同、是其祖先或位于其内;等于宿主 HOME 或为其祖先(位于 HOME 内允许,嵌套在 home volume 之上);与 HOME 内的保留路径相同、是其祖先或位于其内:CLI 状态 `~/.claude`、`~/.claude.json`、`~/.codex`、`~/.grok`、`~/.gemini/antigravity-cli` 与工具更新屏蔽目录 `~/.local/share/claude`、`~/.codex/packages`、`~/.grok/downloads`,因此 `~/.local`、`~/.local/share` 同样拒绝,`config check` 即可报告;与 `/run/agentbox` 互为祖先;与同一文件中其他 `[[mount]]` 互为祖先;
* 覆盖镜像中已存在的路径(例如 `/usr/local/lib/foo`)不拒绝,由 `doctor` 警告;
* 默认 `ro`。容器内 root(第 6 节)仍无法写 `ro` 挂载;`rw` 挂载在 Linux rootful Docker 下会被 root 写入 root 属主文件,与 workspace 相同。

### 15.3 设备规则

* 仅 Linux 宿主;macOS 宿主上 Docker 运行在虚拟机内,宿主设备节点无法传入,存在 `[[device]]` 时拒绝创建并说明原因;
* `path` 须为 canonical 的字符或块设备节点,以 `--device <path>` 同路径传入(默认 `rwm`);
* 设备访问以 grant 为准:列入 `[[device]]` 即授予该设备。容器以 `--user <uid>:<gid>` 运行,只带主组;Agentbox 对每个设备节点的宿主属组追加 `--group-add <gid>`。rootful 下容器内用户由此获得该属组的访问权,与宿主用户是否在该组无关;容器内本有免密 `sudo`(第 6 节),宿主属组从来不是安全边界。rootless 下组映射到 subgid,容器内可能仍无法访问(未实测)。`doctor` 对宿主用户本身无权读写的已授权设备给出 info;
* NVIDIA GPU 经顶层 `gpu = true` 授予,不经 `[[device]]`。拒绝 `/dev/nvidia*`、`/dev/nvidia-caps/*` 及字符设备主号 195(包括自定义路径),错误提示删除对应 device 并在所有表之前加入 `gpu = true`。动态主号的 UVM/caps 依路径拒绝,不读 `/proc/devices`。其他设备如 `/dev/dri/*` 沿用一般规则。

#### 全量 GPU 授权

`gpu` 必须是顶层布尔值并位于所有 `[[mount]]` / `[[device]]` 等表之前;表内误写会报未知键并提示移到所有表之前。省略和 `false` 等价,非 Linux 宿主拒绝 `true`。启用通过 `--gpus all` 请求全部 NVIDIA GPU,可与 rootful proxy 同用;不设置 `NVIDIA_DRIVER_CAPABILITIES` 或 `CUDA_VISIBLE_DEVICES`,HOME/镜像探测等辅助容器不继承授权。宿主须先配置 NVIDIA Container Toolkit,rootless 另需 rootless Toolkit 配置,Agentbox 不修改 daemon 或自动安装驱动。

GPU 为共享资源,不独占、不调度、不提供显存/算力配额。CUDA runtime、cuDNN、框架或编译器由项目环境/派生镜像提供,无需更换为 CUDA 专用基础镜像。任务可用 `CUDA_VISIBLE_DEVICES` 选卡,不改变授权;编号可能与宿主不同,精确对应应查询 UUID。保持默认独立 PID namespace,不开放宿主 `/proc`、Docker socket、特权或额外 capability。NVML 可能仍显示外部任务信息,接受该残留,不拦截或伪装输出,外部 PID 不可直接作为容器信号目标。

### 15.4 变更与 stale

* 挂载、设备与 GPU 开关只在 docker create 时读取。规范化后的 grant(挂载按 `path` 排序,含 `mode`;设备按 `path` 排序,含宿主属组 gid)计算 sha256,写入 label `agentbox.grants-digest`;仅启用 GPU 时在 network 记录之后、mount 之前追加 `gpu all` 摘要记录,省略/false 的旧摘要保持不变;`permission` 不进入摘要。无 grant 文件时为空集合的摘要。缺少该 label 的旧容器视为空集合,不因升级而整体变为 stale;
* grant 摘要与当前文件不一致(含设备属组变化)时 `agentbox list` 标记 `stale-grant`(区别于镜像的 `stale`),grant 文件不可读或校验失败时标记 `grant-error`;会话中两者都记为提示(`03` 第 6 节)。不自动换容器,由用户执行 `agentbox grant apply`(第 11 节),它保存可写层后换容器,不丢失容器内安装的内容;
* grant 文件读取或校验失败时:容器不存在则以退出码 95 拒绝创建;容器已存在则照常复用——挂载与设备只在 create 时使用,已有容器的配置本身有效——并记为提示,`list` 与 `doctor` 报告错误。`permission` 非法或 TOML/未知键错误属于 Decode 失败,已有容器的本次会话也以退出码 95 失败(第 8.6 节);
* 校验失败有两类来源。文件内容错误:TOML 语法、未知键、`workspace` 不匹配(多为从其他 workspace 复制)、路径为空或非绝对、含 `:`、非 canonical(例如 `/opt/xilinx` 是指向 `/tools/Xilinx` 的 symlink,macOS 上 `/tmp` 解析为 `/private/tmp`)、`mode` 非法、命中第 15.2/15.3 节的拒绝规则、设备重复、macOS 上存在 `[[device]]`。宿主状态变化:挂载源被删除或重命名、NAS 或移动硬盘未挂载、USB 设备拔出或重新枚举为其他节点、目录被换成 symlink、权限变化。后一类意味着同一文件可能今天有效、明天失效,校验只以创建那一刻为准;
* `network = "proxy"` 依赖的 `[proxy]` 段与 Docker 平台支持在加载 grant 后立即校验:首次创建、`grant apply`、`upgrade`、`reset` 及其续做在写入 operation 之前失败;status 按 invalid grant 报告,`grant check` 同样报告;grant 无效期间 status 不提示 `agentbox grant apply`/`upgrade`/`reset`(它们必然失败),待应用的变化只提示先修正 grant 并运行 `agentbox grant check`,会话也不显示升级提示;
* Docker 不支持对已存在容器增删挂载,因此修改挂载列表只能换容器(`agentbox grant apply`)。经宿主 root 的 mount propagation 或 `nsenter` 热挂载只适用于 Linux、需要宿主 root,且须借 symlink 维持路径一致而破坏 realpath 一致性,不采用;
* 挂载源**目录内容**的变化实时可见,无需 recreate。例外是源目录本身被替换(删除后重建、重命名、升级时换新目录):bind mount 绑定的是 create 时的目录,容器会继续看到旧目录。create 时把每个挂载源的 `(dev, inode)` 记入 `run/<container>/grants.json`,`doctor` 与当前宿主 stat 比较,不一致时提示 `agentbox grant apply`。

GPU 开关变化须 `agentbox grant apply` 换容器,stop/start 不能改变请求;不要求单独拉取基础镜像。编辑 grant 或 grant apply 失败都不会撤销旧容器的 GPU:失败时旧容器保留原请求,重跑同一命令续做。维护继续遵循忙碌拒绝、HOME/可写层保留与失败恢复规则。

NVIDIA Toolkit 为 bind mount 在 rootfs 创建的空目标(`/usr/bin/nvidia-*`、驱动库、`/usr/lib/firmware/nvidia/<版本>/*.bin`)及指向它们的库软链会被 docker commit 带入快照。保存可写层后的新容器启动并完成 ensure-user 后,以容器 root 删除这些 0 字节文件、无非空目标的 `libcuda*` / `libnvidia-*` 软链及清空的固件目录,有删除时运行 `ldconfig`。真实或正在挂载的文件不为空,因此 GPU 开启的新容器同样适用,也清掉驱动升级后遗留的旧版本空目标。规则只按名称与空文件判断,用户自建的同名空文件同样会被删除。清理失败只警告,不使维护失败:残留不授予 GPU 访问。全新创建与 reset 不经快照,不执行清理。

实际状态从 inspect 的 `HostConfig.DeviceRequests` 核对:无请求为关闭;恰好一条、Count=-1、无 DeviceIDs/Options、Driver 为空或 nvidia、Capabilities 任一组包含 gpu 为全部;其余不匹配。缺少 HostConfig 或 inspect 失败为未知,不假定通过且不阻止维护自行检查。候选除 digest/bind mounts 外也须核对实际请求。候选启动失败即清理候选并保留旧容器的原有运行状态。保留 Docker 原因并提示配置 Toolkit 或关闭 GPU 后 `grant apply`,不回退无 GPU 容器。

GPU 容器启动成功后将宿主 `/proc/driver/nvidia/version` 首行原子记录为 run 目录的 `gpu-driver`;读取失败移除旧记录。进入会话前,实际全部 GPU 且运行中的容器若驱动记录变化,在启动锁内检查会话,空闲则 stop/start 并更新记录,有会话则拒绝进入并提示结束会话后重试。不终止任务,不循环重试;无记录/无法读取不重启。手动 stop/start 同样更新记录。同版本驱动的挂载重新注入已有原型证据,真实驱动升级后的恢复仍待维护窗口验收。

### 15.5 宿主二进制兼容性

挂载工具链中的宿主二进制能否在容器内运行,取决于架构与 C 库:

* 架构:镜像与宿主一致(第 5 节),无需检查;
* glibc:镜像基于 Debian trixie(glibc 2.41)。宿主 glibc 更新时,宿主上构建或链接的二进制可能因 `GLIBC_x.y not found` 无法运行,且无法经 apt 补齐。存在 `[[mount]]` 的 Linux 宿主上,`doctor` 比较宿主与镜像的 `getconf GNU_LIBC_VERSION`,宿主更新时警告。面向低版本 glibc 的兼容镜像留待后续;
* macOS 宿主:原生二进制是 Mach-O,挂载后只能使用其中的 Linux ELF 二进制与平台无关内容,`doctor` 对存在 `[[mount]]` 的 workspace 提示这一点;
* 缺失的普通动态库由 agent 在容器内经 `sudo apt-get install` 补齐(第 7 节)。

### 15.6 doctor 检查

对每个存在 grant 文件或 grant 摘要不一致的 managed workspace:

* grant 文件可解析、`workspace` 字段匹配、`permission` 合法或省略、全部挂载与设备通过 15.2/15.3 校验;报告生效的审批默认(`full` 或 `ask`);
* 挂载源 `(dev, inode)` 与 `grants.json` 记录一致(15.4);
* status --details 与 doctor 展示期望 GPU(全部/关闭)、实际请求(全部/关闭/不匹配/未知),以及驱动记录的一致/需重启/未知。只读检查,不执行 nvidia-smi 或创建探测容器,不声称 CUDA 健康;
* daemon DefaultRuntime 为 nvidia 或容器镜像 Config.Env 含 NVIDIA_VISIBLE_DEVICES 时,doctor 警告 gpu=false 仍可能通过 NVIDIA runtime 暴露 GPU,Agentbox 不覆盖该环境变量;
* 挂载目标已存在于镜像中时警告(镜像内容被覆盖);
* 挂载目录内指向挂载范围之外的 symlink(绝对路径,或相对路径经 `..` 逃逸)给出警告,列出前若干条。扫描限制深度与条目数,只在 `doctor` 中执行,不在会话路径上执行;
* glibc 比较与 macOS 提示(15.5);镜像 glibc 版本每次 `doctor` 只取一次;
* `~/.config/agentbox/workspaces/` 下未对应任何 managed workspace 的 orphan 文件。

`doctor` 还检查每个 managed workspace root 是否等于宿主 HOME 或为其祖先,并报告冲突。
