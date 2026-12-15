# Workspace grants

> 没有显式 grant 的宿主路径不进入容器。

workspace grant 文件记录创建容器时固化的授权（额外挂载、设备、GPU、共享内存、CUDA Toolkit、网络模式、uv/conda 共享），以及每次 exec 读取的 `permission` 与会话列表。命令与示例见[用户文档](../user/usage.md#grant)。

## 1. 文件位置与解析

```text
~/.config/agentbox/workspaces/<project>-<short-hash>.toml
```

`<project>` 与 `<short-hash>` 与容器名取值相同，避免同名 workspace 冲突。文件不存在即空 grant。不在项目目录读写任何 grant 文件：仓库内容不能给自己授予宿主访问。

* `workspace` 必填，必须等于该 workspace 的 canonical path。hash 单向，文件内路径用于校验以及人和 `doctor` 反查归属；不一致（多为从其他 workspace 复制）时拒绝。
* 顶层键（`permission`、`network`、`gpu`、`shm_size`、`cuda`、`uv`、`conda`）须写在所有 `[[mount]]` / `[[device]]` 等表之前，否则 TOML 把它归入最后一个表；此时报未知键并提示移到所有表之前。
* 未知键（如 `[[mounts]]`、`Mode`）是校验错误：grant 是显式授权，拼错的键若被忽略会得到空 grant，摘要与无文件相同，用户无从察觉。
* 解析分两步：Decode（TOML、未知键、`workspace`、`permission`、`network`、会话列表）不访问宿主；随后校验挂载、设备与宿主派生资源。create 两步都做；已有容器的 exec 只需 Decode 的 `permission` 与会话列表，挂载源缺失时仍能应用审批默认（[agent 配置](agent-config.md#5-审批起始默认与内层沙箱)第 5 节）。
* 会话列表复用全局 `[session] env`、投影段 `keys` 与 `[routing.host_commands]` 的形状，不检查挂载源、不计入 digest；其他 `session.*` 与 `routing.*` 键视为未知键。
* 不支持 env、`/etc` 等宿主配置透传，也不处理 license、hostname、MAC 绑定。工具链所需的环境由 agent 在容器内自行设置。

### 1.1 模板

`manage` 首次登记时以原子写入、`0600` 生成模板（`agentbox grant edit` 在文件缺失时也生成），使编辑时机落在容器创建之前。模板只含已填好的 `workspace` 与注释掉的示例，解析为空 grant，摘要与无文件相同，因此生成模板不会使已有容器变为 `stale-grant`。Linux 专属键（`gpu`、`cuda`、`conda`、`uv`、`[[device]]` 示例）只写入 Linux 模板，macOS 模板注明不支持设备透传。

已存在的文件一律不覆盖，也不提供 `--force`（删除后再 `manage` 即重新生成）。用户未必记得写过该文件，因此 `manage` 遇到已存在的文件时登记照常成功，同时在 stderr 给出警告与摘要；校验失败时也只说明容器创建会被拒绝：宿主状态在创建前还可能变化，创建时会再次校验。

## 2. 挂载规则

* 目标路径恒等于源路径，不支持重映射。
* `path` 必须是绝对路径且已是 canonical 形式；经 symlink 或非 canonical 时报错并给出 canonical 路径，不静默替换，也不额外挂载原路径。
* `path` 不得含 `:`（`--device` 与旧容器的 `-v` 记录以 `:` 分隔），设备同样适用。
* 源必须存在且是目录或 regular file；socket、设备节点等拒绝（设备走 `[[device]]`）。macOS 上源须位于 Docker 可共享目录。
* **拒绝的源**：`/`；`$HOME` 本身；`~/.ssh`、`~/.claude`、`~/.codex`、`~/.grok`、`~/.gemini`、`~/.config`、`~/.aws`、`~/.gnupg`、`~/.docker`、`~/.kube`、`~/.agy-powerline` 及其子路径；`/etc`、`/proc`、`/sys`、`/dev`（含 `/dev/shm`）、`/run`、`/var/run`、`/boot` 及其子路径；任意 `docker.sock`；深度不足 2 的路径。`$HOME` 下的其他子目录允许。
* **拒绝的目标关系**：与 workspace root 相同、是其祖先或位于其内；等于宿主 HOME 或为其祖先（位于 HOME 内允许，嵌套在 HOME volume 之上）；与 HOME 内的 CLI 状态路径或工具更新目录相同、是其祖先或位于其内（因此 `~/.local`、`~/.local/share` 同样拒绝）；与 `/run/agentbox` 互为祖先；与同一文件中其他 `[[mount]]` 互为祖先。
* 覆盖镜像中已存在的路径（如 `/usr/local/lib/foo`）不拒绝，由 `doctor` 警告。
* 默认 `ro`，容器内 root 仍无法写 `ro` 挂载；`rw` 挂载在 rootful Docker 下会被容器内 root 写入 root 属主文件，与 workspace 相同。

## 3. 设备规则

* 仅 Linux 宿主；macOS 上 Docker 运行在虚拟机内，宿主设备节点无法传入，存在 `[[device]]` 即拒绝。
* `path` 须为 canonical 的字符或块设备节点，以 `--device <path>` 同路径传入（默认 `rwm`），重复列出报错。
* 列入 `[[device]]` 即授予该设备。容器用户只带主组，Agentbox 对每个设备节点的宿主属组追加 `--group-add <gid>`（去重，跳过主组）。rootful 下容器内用户由此获得该属组的访问权，与宿主用户是否在该组无关；容器内本有免密 sudo，宿主属组不是安全边界。容器内没有对应组名时 `id -Gn` / `groups` 报找不到组名，数字组照常生效。`doctor` 对宿主用户本身无权读写的已授权设备给出 info。
* NVIDIA GPU 只经顶层 `gpu`（`true` / `"toolkit"` / `"cdi"`）授予：拒绝 `/dev/nvidia*`、`/dev/nvidia-caps/*` 及字符设备主号 195（覆盖 udev 自定义名称），提示改写方式。动态主号的 UVM/caps 依路径拒绝，不读 `/proc/devices`。原因见 [GPU](gpu.md#1-授权语义)第 1 节。`/dev/dri/*` 等其他设备沿用一般规则。

## 4. 其他顶层授权

* `permission`：`"full"`（默认）或 `"ask"`，每次 exec 读取，不进 digest，非法值以 95 失败（[agent 配置](agent-config.md#5-审批起始默认与内层沙箱)第 5 节）。
* `network`：`"default"` 或 `"proxy"`，进入 digest（[网络代理](network-proxy.md#1-定位与平台)）。proxy 依赖的 `[proxy]` 段与平台支持在加载 grant 后立即校验：创建与各维护命令在写入 operation 之前失败；grant 无效期间 status 只提示先修正 grant 并运行 `agentbox grant check`，不提示必然失败的维护命令。
* `gpu`、`shm_size`、`cuda`：见 [GPU](gpu.md)。
* `uv = true`：仅 Linux rootless，宿主须有 uv。共享宿主 uv 缓存的联合视图、宿主代办的硬链接与宿主托管 Python（label `agentbox.uv-python`）见[工具层](tool-layer.md#10-uv-共享缓存uv--true)第 10 节，对外行为见[用户文档](../user/python.md#复用宿主-uv-缓存uv--true)。
* `conda = true`：仅 Linux，只读挂载宿主 conda 与包缓存，宿主 prefix 记录在 label `agentbox.conda`（[工具层](tool-layer.md#9-condaconda--true)第 9 节、[用户文档](../user/python.md#复用宿主-condaconda--true)）。

## 5. Digest 与变更

* 挂载、设备、GPU、共享内存、CUDA、uv、conda 与网络只在 docker create 时读取。规范化后的 grant（挂载按 `path` 排序含 `mode`，设备按 `path` 排序含宿主属组 gid）计算 sha256，写入 label `agentbox.grants-digest`。顶层键只在启用或显式设置时追加记录，省略与默认值的摘要不变，新增键不会让所有已有容器变为 stale。`permission` 与会话列表不进入摘要；缺少该 label 的容器视为空集合。
* 宿主派生资源（CUDA Toolkit 默认目录、uv Python 目录、conda prefix）不进 digest，而在创建时记录于 label，此后该容器的挂载校验与诊断只使用 label 记录；宿主侧变化由 status/doctor 比较 label 与当前宿主后提示 `agentbox grant apply`。
* 摘要与当前文件不一致（含设备属组变化）时 `list` 标 `stale-grant`（区别于镜像的 `stale`），文件不可读或校验失败时标 `grant-error`；会话中两者都记为提示（[会话执行](session-execution.md#6-进度与提示notices)第 6 节）。不自动换容器。
* 读取或校验失败时：容器不存在则以 95 拒绝创建；容器已存在则照常复用（挂载只在 create 时使用，已有容器的配置本身有效）并记为提示。Decode 失败（TOML、未知键、`permission` 非法）时已有容器的本次会话也以 95 失败。
* 校验失败有两类来源：文件内容错误，以及宿主状态变化（挂载源被删除或重命名、NAS 或移动硬盘未挂载、USB 设备拔出或重新枚举、目录被换成 symlink）。后一类意味着同一文件可能今天有效、明天失效，校验只以创建那一刻为准。
* `agentbox grant apply` 保存可写层后用当前 grant 与宿主派生资源换容器（流程见[升级与迁移](upgrade-and-migration.md#7-保留可写层的替换)第 7 节）；只涉及会话级项时不动容器；容器尚未创建时等到创建时生效。
* **挂载遮蔽**：新增或改变的挂载会遮住旧容器中已有内容时，替换前列出路径并确认。内容检查在旧容器内进行，为尽力而为，无法检查的路径列为 `not checked`；被遮住的内容仍在可写层中，去掉挂载即可见。替换 HOME、覆盖 HOME 中保留的 CLI 状态路径或 `/run/agentbox` 的挂载只比较路径，始终拒绝。
* Docker 不支持对已存在容器增删挂载，因此改挂载只能换容器。经宿主 root 的 mount propagation 或 `nsenter` 热挂载只适用于 Linux、需要宿主 root，且须借 symlink 维持路径一致而破坏 realpath 一致性，不采用。
* 挂载源**目录内容**的变化实时可见。源目录本身被替换（删除后重建、重命名、升级换新目录）时 bind mount 仍指向 create 时的目录：create 时把每个挂载源的 `(dev, inode)` 记入 run 目录的 `grants.json`，`doctor` 与当前宿主 stat 比较，不一致时提示 `agentbox grant apply`。

## 6. 宿主二进制兼容性

挂载工具链中的宿主二进制能否在容器内运行，取决于架构与 C 库：

* 架构：镜像与宿主一致，无需检查。
* glibc：镜像为 Debian trixie（glibc 2.41）。宿主 glibc 更新时，宿主上构建的二进制可能因 `GLIBC_x.y not found` 无法运行，且无法经 apt 补齐。存在 `[[mount]]` 的 Linux 宿主上 `doctor` 比较宿主与镜像的 `getconf GNU_LIBC_VERSION`，宿主更新时警告。
* macOS 宿主：原生二进制是 Mach-O，只能使用挂载中的 Linux ELF 与平台无关内容，`doctor` 对存在 `[[mount]]` 的 workspace 提示。
* 缺失的普通动态库由 agent 在容器内经 `sudo apt-get install` 补齐。

## 7. doctor 检查

对每个存在 grant 文件或摘要不一致的 managed workspace：

* 文件可解析、`workspace` 匹配、`permission` 合法、挂载与设备通过校验，并报告生效的审批默认；
* 挂载源 `(dev, inode)` 与 `grants.json` 一致；
* 挂载目标已存在于镜像中时警告；
* 挂载目录内指向挂载范围之外的 symlink（绝对路径，或相对路径经 `..` 逃逸）给出警告并列出前若干条；扫描限制深度与条目数，只在 `doctor` 中执行，不在会话路径上执行；
* glibc 比较与 macOS 提示，镜像 glibc 版本每次 `doctor` 只取一次；
* `~/.config/agentbox/workspaces/` 下未对应任何 managed workspace 的 orphan 文件。workspace 改名或移动后旧文件成为 orphan，随旧 workspace 由 `unmanage --id` 删除，不自动迁移。`grant apply`、`upgrade`、`reset` 不删除 grant 文件。

GPU、共享内存与 CUDA 的检查见 [GPU](gpu.md#6-诊断)第 6 节。
