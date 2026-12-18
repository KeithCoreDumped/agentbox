# 统一工具层与包管理器接入

容器内的 claude、codex、grok、agy、ccstatusline、uv/uvx、gh 来自宿主维护的只读工具层，uv、pip、conda 的配置由宿主生成，uv 缓存与托管 Python 可按 grant 复用宿主资源。对外约定见 [配置 · 工具层](../user/configuration.md#工具层) 与 [Python 镜像源与 conda](../user/python.md)；镜像侧的固定入口见[镜像](image.md#2-固定入口)第 2 节。

## 1. 原则

* 容器内工具版本恒等于宿主当前版本；宿主没有的工具容器内也没有，不下载、不在镜像中兜底，agent 需要时自行安装。
* 宿主升级、新增、删除工具或更换安装方式，下一次 managed 调用即生效，不换容器。
* 不保证 CLI 兼容性，不设最低版本；`--version` 始终走宿主（[shim 与 routing](shim-and-routing.md#8-版本探测)第 8 节）。

## 2. 布局

```text
宿主  $XDG_DATA_HOME/agentbox/tools/        默认 ~/.local/share/agentbox/tools，Linux 与 macOS 相同
        <tool>/<version>-<identity>/        一个版本一个目录，含 bin/<cmd> 与 .agentbox-source.json
        <tool>/current                      -> <version>-<identity>，原子替换的相对软链接
        <tool>/.lock                        该工具的填充与发布锁
      <state>/empty/                        更新器目标上只读空挂载的源（第 6 节）
      <run>/ro/tools/bin/<cmd>              -> /opt/agentbox/tools/<tool>/current/bin/<cmd>
      <run>/ro/tools.json                   本次刷新选中的版本、来源方式与问题
容器  /opt/agentbox/tools                   工具层根目录，只读挂载
      /run/agentbox/ro/tools/bin            PATH 中位于 /usr/local/bin 之前
```

* 根目录与 `<state>/empty` 在创建容器时以 `--mount` 只读挂载一次，此后只增删其下子项，从不删除或替换根目录本身：bind mount 绑定的是创建时的目录，替换后运行中的容器仍看到旧目录。创建与启动前确保两者存在。
* managed 会话执行具体版本路径 `/opt/agentbox/tools/<tool>/<version>-<identity>/bin/<cmd>`，不经 `current`，避免刷新与启动之间被并发发布切换（[shim 与 routing](shim-and-routing.md#4-递归护栏)第 4 节）。容器终端经 `current` 看到最近一次刷新的结果。
* 版本目录名带源身份：同版本重装得到新目录，不会替换运行中进程使用的文件。宿主来源的身份是源内全部文件 `(dev, inode, size, mtime)` 的哈希；下载来源的身份是名称、版本、架构、地址与校验值的哈希。
* 元数据或任一 `bin/<cmd>` 不完整的版本目录视为中断残留，删除后重新填充。
* 路径由 XDG 变量推导，假定不同启动方式下保持稳定，与配置、状态目录相同。

## 3. 宿主解析

沿用 shim 查找真实 CLI 的规则（跳过私有 shim 目录与自身，[shim 与 routing](shim-and-routing.md#3-host-passthrough)第 3 节），得到每个工具的源（文件或目录）、执行路径与版本：

| 工具 | 识别 | 源 |
|---|---|---|
| claude | native 版本文件，或 npm 包内的 `claude.exe` | 该 ELF |
| codex | standalone release 目录，或 npm 布局下 `@openai/codex-linux-<arch>/vendor/<triple>/` | 目录，执行 `bin/codex` |
| grok | `~/.grok/downloads/grok-linux-*`，或 npm `@xai-official/grok-linux-<arch>` | 该 ELF |
| uv | 入口 ELF 与同目录的 `uvx` | 只取这两个文件 |
| ccstatusline | npm 包内 `dist/ccstatusline.js` | 包目录 |
| 其他 | 入口本身 | 该 ELF |

* 执行目标必须是与容器架构一致的 Linux ELF。shell/Node 包装脚本、Mach-O、Windows 程序与 musl 动态链接 ELF 按“宿主没有可用安装”处理，doctor 报告原因。
* codex 直接执行原生程序，不经 Node 包装器，因此不注入 `CODEX_MANAGED_*`。
* ccstatusline 只支持依赖已打包进单文件 `dist/ccstatusline.js`（`package.json` 无 `dependencies`）的版本，与平台无关，以镜像 Node 经启动脚本运行；旧版本不可用，提示升级宿主 ccstatusline，不联网、不物化 npm 依赖。
* 版本优先取路径或 `package.json`，否则执行一次宿主 `--version`，结果按源身份缓存在 `<state>/tools/versions/`。

## 4. 填充与发布

| 平台 | 宿主有 | 宿主没有 |
|---|---|---|
| Linux | 硬链接宿主安装；跨文件系统（`EXDEV`）或 `protected_hardlinks`（`EPERM`）时复制并 `fsync`，不尝试 reflink | 不可用 |
| macOS | claude、codex、grok、agy 下载与宿主同版本的 Linux 产物；uv、gh 下载 release manifest 固定版本；ccstatusline 硬链接或复制宿主安装 | 不可用 |

* 工具层位于 HOME 下，默认与宿主安装同一文件系统，硬链接零复制、毫秒级完成。目录源逐文件硬链接，源内的相对软链接原样保留。
* 下载来源与校验：claude 为官方分发 manifest 的 SHA-256；codex 为 GitHub release 资产 digest（优先完整 `codex-package`）；agy 为 GitHub release 的 glibc 归档 digest；grok 为 npm 包 integrity，包内 Brotli 压缩的二进制由纯 Go 解码，不依赖宿主 Node；uv、gh 为 manifest 中的 SHA-256（manifest 缺失时用内嵌的 `environment/tools.json`，由 `make tools-pin` 生成）。解包拒绝绝对路径、越界链接、位于已有软链接之下的条目与特殊文件，并限制大小。
* 下载只使用 `[tools.mirrors]` 与标准代理环境变量，不读取宿主 npm registry 或 uv index：它们可能携带凭据或只在宿主网络可达。
* 进度写 stderr，只含主机名，不含 URL 路径、查询参数或凭据；定期显示字节数与速度，长时间无数据时提示中断后配置代理或镜像。不设总时限、不自动重试；中断时删除临时目录、释放锁、不发布，下一次调用重试。
* 发布在 `<tool>/.lock` 下进行：临时目录填充、`fsync` 后 rename 为版本目录，再以“临时软链接 + rename”原子替换 `current`；同时删除 current 与上一个 current 之外的版本及残留临时项。
* 不做 GC 或进程占用检测。Linux `unlink` 后已打开的文件对进程仍有效，保留上一个版本覆盖“刷新到 `docker exec`”之间恰好发布新版本的窗口。代价：多文件工具（如 codex release 目录中的辅助程序与资源）若跨越两次宿主升级后才按路径懒加载文件会失败，只能重启会话；macOS 上删除已打开文件的表现取决于 Docker VM 的文件共享实现。

## 5. 刷新

* 每次 managed 调用先逐个准备工具（可能下载），不持有 workspace 的 provisioning 锁或 run 目录刷新锁；随后在 run 目录锁内重写 `tools/bin` 软链接与 `tools.json`，宿主已没有的工具删除链接。容器启动在 provisioning 锁内离线刷新：只使用已发布版本，不下载，也不等待其他进程持有的工具锁。
* 失败隔离：宿主有该工具但准备失败时沿用已发布的 `current` 并警告（会话提示 `tool-fallback`，[会话执行](session-execution.md#6-进度与提示notices)第 6 节），没有已发布版本则该工具不可用。本次请求的 CLI 不可用时快速失败并说明恢复方式；其他工具不可用不打断会话。工具准备从不阻止容器创建或启动。
* 软链接与 `tools.json` 位于 run 目录只读部分，容器不能改动；旧 run 布局下它们在容器可写目录中，改动只影响该容器，下一次调用覆盖。宿主读取 `tools.json` 时不跟随链接、限制大小，doctor 打印前替换控制字符。
* `uv = true` 的容器中 `uv`、`uvx` 链接指向 `/usr/local/bin/agentbox-exec`（第 10.2 节）；`conda` 链接由包管理器配置写入同一目录（第 9 节）。

## 6. 容器内更新与影子安装

* 在 HOME 下的更新器目标 `~/.local/share/claude`、`~/.codex/packages`、`~/.grok/downloads` 上覆盖只读空目录挂载（不经 grant），容器内 uid 0 写入同样得到 `EROFS`，联网时也无法生成不受管的影子版本。不为此设置 `DISABLE_UPDATES` 等变量；agy 改由会话注入 `AGY_CLI_DISABLE_AUTO_UPDATE=true`（[agent 配置](agent-config.md#91-认证模式)第 9.1 节）。
* 挂载点的父目录（`~/.codex`、`~/.grok`、`~/.local/share` 等）在创建前以容器用户预先建立，否则 Docker 以 root 创建，CLI 无法写入自己的状态。grant 挂载不得覆盖这些路径（[grant](grants.md#2-挂载规则)第 2 节）。
* 更新提示：`agentbox-exec` 从执行路径得到宿主版本，与 CLI 自己留在 HOME 中的更新检查缓存比较（codex `~/.codex/version.json`，grok `~/.grok/version.json`；claude 没有可靠缓存，不提示）。只在 stdin 与 stdout 都是终端时向 stderr 输出一行，不联网。宿主上的 `claude update` 等经 host passthrough 执行（[shim 与 routing](shim-and-routing.md#5-host-cli-更新)第 5 节）。
* 影子安装：doctor 在运行中的容器里检查更新器目标（非空即说明只读挂载缺失）、`~/.local/bin`、`/usr/local` 下的 CLI 入口与 npm 包，以及 uv、uvx、gh 的常见安装位置，报 warning，不阻止会话。uv、gh 只在宿主提供该工具时才算影子安装；项目 venv 内的 uv 不检查。

## 7. 诊断

doctor 只读，不准备、不下载。对每个工具报告宿主来源与版本或“宿主没有”（info）、已发布版本、工具锁被占用；对每个容器报告最近一次刷新的方式与问题（退回旧版本、不可用、网络失败附代理与镜像指引，退回复制为 info）；用 `debug/elf` 读取宿主 ELF 所需的最高 `GLIBC_x.y` 与镜像 2.41 比较，高于镜像时报 fail；工具层只保留当前与上一个版本，记录的版本目录已被删除时报 info，由下一次 managed 会话刷新记录；检查工具层与只读空挂载是否存在（只比较路径与来源，不比较 inode）；以及第 6 节的影子安装。

## 8. 包管理器配置（仅 Linux）

* 每次 managed 调用前，宿主读取配置并生成 run 目录只读部分的 `config/{uv.toml,pip.conf,condarc}`，内容不变时不写，写入为临时文件加 rename。容器经镜像软链接 `/etc/uv/uv.toml`、`/etc/pip.conf` 与创建时固定的 `CONDARC` 读取。不在创建时固化：环境变量需要换容器才能改变，单文件 bind mount 绑定 inode，编辑器“写新文件再改名”后容器看不到。
* macOS 上删除这些生成文件，不注入任何配置。
* 源无法读取或解析时保留上一次生成的文件（首次则只写 Agentbox 自己的键），会话照常并提示 `package-config-fallback`，doctor 报 warning：一次错误的编辑不阻断会话，也不清空配置。
* 不写入宿主专用的键，doctor 只列键名不列值：uv 的 `cache-dir`、`python-install-dir`、`tool-dir`、`tool-bin-dir`；本地路径的 `find-links`；含凭据的 URL（userinfo、conda `/t/<token>/` 路径段、名字整词匹配密钥的查询参数），uv 中移除整个 `[[index]]` 项。不转发代理设置；宿主进程环境中的 `UV_*` 不自动传入。
* uv：取第一个存在的系统级配置（`XDG_CONFIG_DIRS` 优先于 `/etc`）与用户级配置，表递归合并，高优先级数组放在前面。它在容器内是系统级配置，容器 HOME 与项目中的配置仍可覆盖。
* pip：按 XDG global、`/etc/pip.conf`、旧版用户、新版用户、`PIP_CONFIG_FILE` 的顺序合并，只写 index 相关键。pip 缓存不共享：缓存目录不可写时 pip 会整体禁用缓存，没有只读复用模式。

## 9. conda（`conda = true`）

* 仅 Linux，grant 校验拒绝 macOS。prefix 按 `CONDA_EXE`、PATH 上的 `conda`、常见安装位置探测；创建时把 prefix 与 `conda config --show pkgs_dirs` 中现存的目录以同路径只读挂载，路径与 `(dev, inode)` 记入 label。prefix 写死在 shebang 与文件内容中，只能同路径挂载。
* 记录的 prefix 不可变：此后校验、刷新与诊断只用 label 中的值，缺失时 managed 调用前报错，不退回其他探测结果，避免静默换成挂载集合不同的安装。已记录目录的 dev/inode 变化由 doctor 提示 `agentbox grant apply`；宿主新增的包缓存目录不挂载。
* 挂载路径拒绝恰为 `/`、`/usr`、`/usr/local`、`/opt`、`/home`、`$HOME`（会整体替换容器内目录）、系统目录与 grant 拒绝的 HOME 敏感目录，并拒绝与同一容器的其他 bind mount 相同或互为祖先。
* 生成的 condarc 复制宿主 `~/.condarc`（保持 channel 一致以命中缓存），`pkgs_dirs` 改为 HOME 卷中的私有 `~/.cache/agentbox/conda-pkgs` 加宿主缓存目录，`envs_dirs` 改为 `~/.conda/envs`；conda 只向第一个可写的 pkgs 目录写入。conda 跨配置源合并列表参数并总是加入 `<root_prefix>/envs`，因此 base 与 prefix 下的宿主 env 只读可见、可按名字激活。
* `tools/bin/conda` 指向 `<prefix>/condabin/conda`，不把 `<prefix>/bin` 加入 PATH，避免遮蔽镜像 Python。
* 撤销：快照会继承旧 conda label 与 `CONDARC`，新容器显式写空 label、以无值 `--env CONDARC` 删除继承值，并从 docker 客户端环境去掉宿主 `CONDARC`。
* bind mount 之间不能硬链接，conda 从共享缓存创建环境时复制文件：省下载与解包，不省环境本身的空间。

## 10. uv 共享缓存（`uv = true`）

仅 Linux rootless：macOS 在 grant 校验时拒绝；rootful 在创建前以配置错误拒绝，因为以 root 运行的 dockerd 访问不了未设 `allow_other` 的用户 FUSE 挂载。宿主须有 uv（工具层只透传，不下载），否则 grant 解析、创建与 `grant apply` 报错；已有容器的宿主随后移除 uv 时 doctor 报 error，会话提示 `uv-host-missing`。开关改变 grant digest，经 `agentbox grant apply` 换容器生效。

### 10.1 联合视图

```text
<C> = $XDG_CACHE_HOME/agentbox/uv
  <lower-id>/upper, <lower-id>/work     按用户、按 lower 划分的私有可写层
  mnt/merged                            fuse-overlayfs 挂载点
  active.json, fuse-overlayfs.log, link-agent.log
fuse-overlayfs -o lowerdir=<lower>,upperdir=…,workdir=…,squash_to_uid=<uid>,squash_to_gid=<gid>,timeout=0 <C>/mnt/merged
容器 --mount type=bind,src=<C>/mnt,dst=/opt/agentbox/cache/uv,readonly,bind-recursive=writable,bind-propagation=rslave
```

* lower 为宿主 uv 实际生效的缓存目录：`UV_CACHE_DIR`，否则宿主 uv 配置合并结果中的 `cache-dir`（过滤前），否则 uv 默认位置。不存在、不是目录或与 `<C>` 互相包含时不可用。lower-id 为 lower 规范路径与 `(dev, inode)` 的哈希前缀。
* lower 只读使用，从不写入；copy-up 与新下载写入 upper，`squash_to_uid/gid` 使 copy-up 不需要保留原属主；`timeout=0` 使其他用户随后加入 lower 的条目立即可见。
* 容器绑定固定的父目录而非 merged：直接绑定会固定当时的挂载实例，FUSE 进程退出后容器内只剩 `ENOTCONN`。绑定父目录并设 `rslave`，宿主重挂或切换 lower 会传播进运行中的容器；父目录在容器内只读。需要 Docker ≥ 25，宿主父挂载与 rootless daemon 的挂载命名空间支持子挂载传播。
* 带 label `agentbox.uv=true` 的容器，生成的 uv.toml 总是写入 `cache-dir = "/opt/agentbox/cache/uv/merged"` 与 `link-mode = "hardlink"`（覆盖宿主 `link-mode` 时 doctor 提示），与视图当前是否可用无关；以容器 label 而非当前 grant 文件为准，授权后、换容器前的旧容器不会指向不存在的挂载。
* 每次 managed 调用与容器启动时在锁内确认视图：依赖（`/dev/fuse`、`fuse-overlayfs`、`fusermount3`）存在，merged 为存活的 FUSE 挂载且 lower 未变则直接使用；否则先懒卸载旧挂载，清除 upper 中的 whiteout 与 opaque 标记，再以脱离会话的进程重新挂载并写 `active.json`；可用后删除其他 lower-id 目录。不依赖 systemd，宿主重启或进程退出后由下一次调用拉起。
* 不可用时先卸载旧视图，uv 访问缓存直接报错，不改用私有缓存；会话提示 `uv-cache-unavailable`。旧挂载无法失效时拒绝本次调用。doctor 只读：依赖与宿主缓存可用、只是视图未挂载或已过期时，容器已停止报 info（下次启动时重新挂载），容器运行中报 warning（已打开会话中的 uv 访问缓存失败，直到新会话或 `agentbox exec` 重新挂载）；依赖或宿主缓存不可用时报 fail。
* upper 在同一用户已授权的 workspace 之间共享，不设上限，用容器内 `uv cache prune/clean` 清理。容器内删除 lower 条目只会在 upper 写 whiteout，由于 upper 跨 workspace 共享，每次挂载前复原，使 lower 重新可见。
* 未设 `allow_other`，宿主其他用户与容器内非 0 uid 无法访问 merged。lower 应位于 workspace 之外且不另经 grant 可写暴露：uv 元数据含绝对 archive 路径，可沿其他可写入口操作。

### 10.2 真实硬链接

缓存与 venv 位于不同挂载，容器内 `linkat` 返回 `EXDEV`，uv 只能整包复制。Agentbox 把链接交给宿主在真实文件系统上执行：

* **启动器**：镜像内 `agentbox-exec` 按 argv[0] 充当 `uv`、`uvx`，从 `tools.json` 取本次刷新的具体 uv 版本路径执行。Go 不能在 fork 与 exec 之间执行代码，因此启动器 re-exec 出中间进程，在锁定的线程上设置 `no_new_privs`、安装 seccomp 用户态通知过滤器（只拦截本机架构的 `link`/`linkat`，外来架构与 x32 放行），把 listener fd 交回启动器后 exec uv。启动器始终是 uv 的父进程，按 uv 的退出码退出，转发 SIGTERM、SIGHUP 等定向信号，忽略终端已发给整个进程组的 SIGINT、SIGQUIT。
* **通知处理**：读取 uv 内存中的路径，按 dirfd 与 cwd 解析，目标父目录在容器内解析符号链接（只为功能，不作安全依据），经 `NOTIF_ID_VALID` 确认请求仍有效。源不在 merged 下或目标也在 merged 下时交还内核执行：后者包括 `uvx`、`uv run --with` 在缓存内建立的临时环境，若代办会把与 lower 同 inode 的文件放进 upper，经 merged 写入即修改共享缓存。其余请求发给宿主代办，按其 errno 回复。
* **嵌套调用**：调用链上已有 listener 时安装返回 `EBUSY`，中间进程发出哨兵探针 `linkat(AT_FDCWD, "", AT_FDCWD, "/__agentbox_uv_listener_probe_v1__", 0)`；外层启动器精确匹配后回复 0，其余任何结果都报错且不执行 uv。空源路径使内核执行时必然 `ENOENT`。探针只确认功能，伪造回复的后果仅限本容器改为复制。
* **代办**：每用户一个脱离会话的宿主进程，为每个已授权容器监听 run 目录可写部分的 `uv-link.sock`（容器内 `/run/agentbox/uv-link.sock`），以 `SO_PEERCRED` 确认对端为宿主用户，并与启动器交换协议版本；协议或构建身份不同的代办被替换。managed 调用按需启动代办，并按容器 inspect 登记目标范围；容器的 run 目录消失时代办自动注销该容器。`install.sh` 换入新二进制后运行隐藏命令 `agentbox __link-agent-refresh`：若在运行的代办来自其他构建，停止它，再对每个运行中、带 `agentbox.uv=true` 的容器走与 managed 调用相同的确认视图与登记流程，使新代办立即接管，不必等各容器的下一次会话；没有代办或代办已是当前构建时什么也不做。该步骤尽力而为，失败只打印警告，不影响安装；Python 安装配置取自安装进程的环境，下一次 managed 调用就地更新。代办不信任启动器，校验全部在宿主完成，不复制、不写入缓存。
* **源校验**：相对 merged 的路径必须形如 `archive-v0/<id>/<rel>`（对 uv 缓存格式的唯一依赖，不符时 `EXDEV`）；按 overlay 语义逐段解析 upper 与 lower（与 whiteout 复原同一判定），以 `openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS)` 打开普通文件，经 `/proc/self/fd/<fd>` 链接所核实的 inode；lower 文件在容器内只按 other 位生效，须有 other 读位。
* **目标校验**：范围为 workspace、同路径 rw grant 挂载与该容器的 HOME 卷（宿主前缀为卷 Mountpoint 加子路径）；取最长匹配范围，范围内嵌套的其他挂载排除；在宿主以 `openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS|RESOLVE_NO_XDEV)` 打开父目录；代办凭据比容器宽，按容器凭据检查父目录可写（属主与属组都映射进容器 user namespace，否则须有 other 写与执行位）。范围外返回 `EXDEV`。
* **archive 一致性**：uv 在一个 wheel 已链接部分文件后再失败会中止安装。代办在某个 archive 与目标设备的组合首次请求时，在宿主 upper/lower 上遍历该 archive，判断能否整体链接；任一文件不行则从第一个请求起返回失败，uv 把整个 wheel 改为复制。判定按 archive 目录的 dev、inode、mode、mtime 缓存 30 秒，只用于决定能否整体链接，安全检查在每个请求现场执行。
* **失败分类**：范围外、跨文件系统、权限、archive 不一致与宿主原生 uv 一样退回复制，启动器按类别各提示一次；代办、socket 或 seccomp listener 不可用时 uv 报错而不复制，会话提示 `uv-link-unavailable`。doctor 对代办未运行、来自其他构建或该容器未登记报 info（下一次 managed 调用启动或替换代办并登记），其余失败报 fail。
* **日志与诊断**：`<C>/link-agent.log` 超过 4 MiB 轮转保留 `.1`，记录容器名、拒绝目标、类别与 errno。doctor 显示该容器最近五条失败，检查代办登记、socket、容器 listener 与 lower/upper/目标的文件系统；诊断不启动、不修复代办。
* **限制**：uv 进程树不能经 sudo 提权；uv 退出后脱离进程树的后代调用 `link`/`linkat` 得到 `ENOSYS`；以绝对路径直接执行 uv 绕过启动器，退回复制。设计依赖 uv 逐文件调用 `linkat`、按 wheel 退回复制的行为与 `archive-v0` 布局，宿主升级 uv 后需回归。

### 10.3 宿主托管 Python

* 创建容器时宿主执行 `uv python dir` 取实际生效的目录，不存在则以宿主用户创建，以同路径只读挂载，路径记入 label `agentbox.uv-python`。只读：可写会让容器改写宿主进程执行的解释器。该路径随启动环境变化，不纳入 grant digest，避免不同启动方式间误报；不一致或缺 label 时 status/doctor 提示 `agentbox grant apply`，挂载源缺失时调用前报错。
* 非默认目录时创建容器设置 `UV_PYTHON_INSTALL_DIR` 为 label 路径（uv 配置文件没有对应键）；默认目录或撤销授权时以无值 `--env` 清除快照继承的值，并从 docker 客户端环境去掉宿主同名变量。
* 容器内显式 `uv python install`、`upgrade` 由启动器解析 uv 命令行后，以“操作 + 1–4 个经校验的版本”的结构化请求转交代办，不转发任何选项、地址或镜像；只影响输出的选项与 `--directory`、`--project` 接受，其余选项拒绝。不带版本的 `install` 在容器内按 uv 规则从 `UV_PYTHON` 或 `.python-version(s)` 解析出显式列表；不带版本的 `upgrade` 与任何 `uninstall` 拒绝，避免作用于全部版本或删除宿主 venv 使用的解释器。
* 代办只受理带该 label 且与宿主当前目录一致的容器，以宿主 uv 绝对路径执行，cwd 为代办状态目录下的固定空目录（不读取容器可写的项目配置），环境只含 CLI 每次调用登记时按白名单传入的宿主变量（HOME、PATH、代理与 TLS、Python 下载镜像、uv 配置与缓存位置），同一容器以最后一次登记为准；值可能含凭据，不写日志。同一用户同时只执行一个安装，输出转发上限 1 MiB，容器断开时结束 uv 进程组。
* 隐式下载（`uv venv`、`uv sync`、`uv run` 需要宿主没有的版本）因目录只读失败，不识别也不重试：识别需改为管道读取 uv stderr，会改变 uv 的终端检测。
* doctor 检查 workspace 根目录下 `.venv*` 的 `pyvenv.cfg` 与 `bin/python`，按解释器位置（宿主托管目录两端可用；容器 HOME 与镜像系统 Python 仅容器；宿主系统 Python 仅宿主；workspace 内两端可用）给出警告与恢复方式。

## 11. 换容器的原因

| 变化 | 处理 |
|---|---|
| 宿主工具增删、升级、换安装方式；`[tools.mirrors]`；宿主 uv/pip/conda 配置 | 下一次调用生效，不换容器 |
| 宿主重挂联合视图或切换 lower | 经父目录传播，不换容器 |
| `conda`、`uv` 开关；记录的 conda 目录或 uv 托管 Python 目录变化 | `agentbox grant apply` |
| 镜像新增的固定入口文件 | `agentbox upgrade` 复制进容器 |
| 工具层根目录被外部删除后重建 | 运行中的容器仍绑定旧目录，需重启容器；doctor 不比较 inode，检测不到 |
