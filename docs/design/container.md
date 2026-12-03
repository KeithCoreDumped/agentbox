# 容器创建、文件系统与生命周期

## 1. 镜像

所有 workspace 共用一个与宿主同架构的 base 镜像，只提供运行环境、`agentbox-exec` helper、tini 与 sudo；内容、构建、发布与拉取见[镜像](image.md)。agent CLI 与日常工具由宿主[统一工具层](tool-layer.md)只读挂载到 `/opt/agentbox/tools`；`--version` 探测始终走宿主（[shim 与 routing](shim-and-routing.md#8-版本探测)第 8 节）。

## 2. 创建参数

```text
docker create
  --name <container> --init --cap-drop MKNOD
  --hostname <hostname>                      workspace.md
  --label ...                                workspace.md
  --user <uid>:<gid> | 0:0                   container-user.md
  -e HOME=<host-home> -e USER=<host-user>
  -e AGENTBOX_MANAGED=1 -e AGENTBOX_WORKSPACE=<canonical> -e AGENTBOX_WORKSPACE_ID=<id>
  -e AGENTBOX_PROJECT=<project> -e AGENTBOX_PROFILE=<profile>
  -e AGENTBOX_HOST_PLATFORM=darwin|linux -e AGENTBOX_GUEST_PLATFORM=linux
  -e PATH=<tools-bin>:<默认 PATH>[:/usr/local/cuda/bin]
  --mount type=bind,src=<canonical>,dst=<canonical>
  --mount type=volume,src=agentbox-homes-v1,dst=<host-home>,volume-subpath=homes/<id>/home,volume-nocopy
  --mount type=bind,src=<run-dir>/rw,dst=/run/agentbox
  --mount type=bind,src=<run-dir>/ro,dst=/run/agentbox/ro,readonly
  --mount type=bind,src=<tools-dir>,dst=/opt/agentbox/tools,readonly
  --mount type=bind,src=<empty-dir>,dst=<host-home>/<工具更新目录>,readonly   每个工具更新目录
  --mount type=bind,src=<path>,dst=<path>[,readonly]                         每个 grant 挂载
  --device <dev> --group-add <gid>                                           grant 设备，仅 Linux
  [--gpus all] [--shm-size=<bytes>] [CUDA Toolkit 挂载与 CUDA_HOME]          gpu.md
  [uv / conda 挂载、label 与环境]                                            tool-layer.md
  [--network agentbox-proxy --label agentbox.network=proxy                  network-proxy.md
   --label agentbox.proxy-topology=<digest> -v <run-dir>/resolv.conf:/etc/resolv.conf:ro]
  <image | snapshot> sleep infinity
```

要点：

* **bind 用 `--mount`**：`-v` 的源缺失时 dockerd 在宿主静默创建 root 属主的空目录，`--mount` 则拒绝。`--mount` 按 CSV 解析，含逗号或双引号的字段整体加引号（`internal/mountspec`）。唯一的 `-v` 是代理 workspace 的 `resolv.conf`，由宿主在 create 前写好。较早以 `-v` 创建的容器（`HostConfig.Binds`）读取挂载时与 `--mount` 合并比较。
* **启动前检查 bind 源**：启动已停止的容器前逐个检查 bind 源，缺失时报错并提示恢复该路径，或从 grant 删除该挂载后 `agentbox grant apply`，不调用 `docker start`。status/doctor 对已停止的容器做同一检查（只 stat 源路径）；运行中容器的挂载已生效，不检查。
* **PID 1**：`--init` 提供 tini 收割孤儿；`sleep infinity` 保持容器 running 以供 exec。
* **工具更新目录**：`~/.local/share/claude`、`~/.codex/packages`、`~/.grok/downloads` 以只读空目录覆盖，阻止 CLI 在容器内自更新，版本由宿主工具层决定。
* **固化时机**：env、挂载、设备、GPU 与共享内存只在 create 时固化，改变须换容器。workspace 文件中的 `permission` 与会话列表每次 exec 读取（[agent 配置](agent-config.md#5-审批起始默认与内层沙箱)、[grant](grants.md#1-文件位置与解析)）。
* **创建参数漂移**：统一评估把现有容器与按当前 grant 新建的结果比较（GPU 请求、grant digest、被替换的挂载源、用户、`--init`、HOME、设备与属组、挂载集合，以及 `CapDrop` 是否含 `MKNOD`），不一致即提示 `grant apply`（[升级与迁移](upgrade-and-migration.md#4-统一评估)第 4 节）。

## 3. 运行目录 `/run/agentbox`

宿主 run 目录 `~/.local/state/agentbox/run/<id12>/<serial>/` 本身不挂载（label `agentbox.run-layout=2`）：

* `rw/` 挂到 `/run/agentbox`，放容器可写的内容（`exec/`、`files/`、`uv-link.sock`）；
* `ro/` 只读挂到 `/run/agentbox/ro`，放容器只读的内容（`tools/`、`config/`、`tools.json`、`container.json`），挂载点 `rw/ro` 由宿主创建；
* 其余为宿主专用文件（`reaper.lock`、`reaper.sock`、`proxy-forward.json`、`tunnel.log`、`gpu-driver`、`aux-protocol`、`proxy-route`、`resolv.conf`、`grants.json` 等），留在根目录，不进入容器。

两部分均为目录挂载，宿主以 rename 原子替换的文件容器立即可见。不是 tmpfs，内容随 stop/start 保留；`container.json` 在每次 create 与 start 前由宿主重写。`rw/` 中另有 `tools`、`config`、`tools.json`、`container.json` 指向 `ro/` 的相对软链接，使旧镜像层与旧 helper 使用的路径（`/run/agentbox/tools/bin` 等）继续可用；软链接只影响容器自身视图，宿主不跟随。

**容器可写部分的宿主访问**：容器可把 `rw/` 内任意条目换成指向宿主路径的软链接、FIFO 或设备。宿主对 `rw/` 的一切读写、加锁、列目录与删除都经限定在 `rw/` 上的目录句柄（`os.Root`）以相对名进行，句柄不开在 run 目录根上，`rw/exec -> ..` 之类的链接也到不了宿主专用文件。会话期发现条目类型不对时就地修复：只删除条目本身（不跟随、不递归），重建后会话照常进行；修复后仍失败，或该是文件处是真实目录（不删除其内容），会话以 92 失败，只给出条目名。容器启动前同样修复；reaper 不修复，遇到异常条目直接跳过。

没有 `agentbox.run-layout` label 的旧布局容器把整个 run 目录可写挂到 `/run/agentbox`：整个 run 目录都按容器可写部分对待，宿主文件同样经句柄读写；不为其创建 `reaper.sock`，依赖它的功能提示 `agentbox upgrade` 迁入新布局。

容器可写的宿主路径（workspace、可写 grant 挂载、run 目录的 `rw/`、uv 共享缓存）同时是宿主输入读取的信任边界：宿主读取要投影进容器的文件时，解析一旦进入这些路径就不得逃出，见 [agent 配置](agent-config.md#2-宿主输入读取)第 2 节。

`container.json`（`internal/metadata`）记录 workspace、ID、project、profile、镜像、平台、环境版本与 generation，供容器内工具读取，不写入 API key、token、prompt 或对话内容。

## 4. 文件系统与 HOME

默认只挂载 workspace root、运行目录的两部分、工具层与 HOME 子路径。额外的宿主路径与设备只能经 [workspace grant](grants.md) 显式授予。不自动挂载宿主 HOME、SSH 目录、cloud credentials、browser profile 或 keychain。

### 4.1 HOME volume

容器 `$HOME` 的路径与宿主 HOME 相同，内容来自共享 named volume `agentbox-homes-v1` 的子路径 `homes/<workspace-id>/home`。整个 HOME 持久化（而非按 CLI 列白名单），保留 transcript、索引、子会话、检查点等随 CLI 版本变化的状态；数据留在 Docker 的 Linux 文件系统中，避免 macOS bind mount 的开销。

* 卷由 Agentbox 打标签（`agentbox.managed`、`agentbox.home-layout=shared-volume-subpath-v1`、`agentbox.created-by`）；已存在的同名卷缺这些标签则拒绝接管。
* 创建 workspace 容器前，短命 root 辅助容器初始化卷顶层 `homes/` 的属主，随后以容器用户运行的辅助容器把整卷挂在私有路径，创建并校验 `homes/<id>/home` 与 `identity.json`（workspace、profile、ID、布局版本，不含凭据或对话）。逐级拒绝 symlink；`identity.json` 已存在时须完全匹配，校验失败不覆盖已有数据。辅助容器不运行 agent CLI，不继承 GPU 等 workspace 授权。
* 普通容器只挂载自己的子路径，不把卷根或 `homes/` 挂给普通容器，看不到其他 workspace 的 HOME。容器内有 sudo，隔离依赖只挂载指定子路径，而非卷内目录权限；共享卷不是针对恶意容器内 root 的强安全边界。
* `volume-subpath` 要求子目录预先存在，Docker Engine < 26.1 不支持时创建前失败，不回退到共享 HOME 或宿主 bind mount。

workspace、grant、工具更新目录等挂载点位于宿主 HOME 内时嵌套在 HOME 子路径之上。create 前只挂 HOME 卷的辅助容器以容器用户补建这些挂载点及中间目录（已有路径不改，遇到 symlink 或类型冲突即停止并报告），避免 rootful dockerd 把它们建成 root 属主，导致容器内不可写、删除 HOME 时删不掉。替换容器前预先检查挂载点冲突，使失败发生在保存可写层之前。

删除 HOME（`unmanage` 确认或 `--delete-home`）的辅助容器以 root 运行，不跟随 symlink，先删除 `identity.json` 以外的内容，最后删除 `identity.json`；中途失败时条目仍可识别，可重试。`identity.json` 缺失或无效的条目不删除，只报告原因与手动命令。

缺 `agentbox.home-layout` label 的旧容器（使用按 profile 共享的 `agentbox-home-<profile>` 卷）显示 `legacy-shared-home`，会话被阻断，不接管、不迁移，按[全新安装迁移](../user/migration/fresh-install.md)处理；`agentbox uninstall` 询问后删除旧卷。

HOME 的导出、导入与整卷备份见[用户文档](../user/usage.md#备份与恢复)。

### 4.2 可写层

容器 root filesystem 的可写层可由 agent 经 `sudo` 修改，例如 `sudo apt-get install` 补齐工具链所需的动态库。修改随 stop/start 保留；各维护命令对可写层的处理（保留、重放或丢弃）见[升级与迁移](upgrade-and-migration.md#5-维护命令与锁)第 5 节。

## 5. Provisioning

```text
resolve cwd → canonicalize → 匹配 managed root → resolve profile
↓
加载并校验 config.toml（无效即以 95 失败）
↓
计算 workspace-id / container name
↓
会话锁（共享）→ provisioning 锁 ~/.local/state/agentbox/locks/<workspace-id>.lock
↓
按 label 发现容器
    不存在 → 读取并校验 grant（无效即以 95 失败）
             → 确保 HOME 卷与子路径 → 准备挂载点
             → 写 container.json → docker create → docker start → ensure-user
    已停止 → 检查 bind 源 → 写 container.json → docker start
    运行中 → GPU 驱动变化时恢复（gpu.md 第 3 节）→ reuse
    统一评估镜像、grant 与宿主派生资源，阻断项拒绝，其余收集为提示（session-execution.md 第 6 节）
↓
释放 provisioning 锁 → 确保 reaper（session-execution.md 第 4 节）→ docker exec
```

* provisioning 锁只包住 create/start，不包住 exec，否则并发会话被串行化；共享会话锁使维护命令能等待或拒绝活动会话。
* `docker create --name` 的名字唯一性是原子的，冲突时重新按 label 查询兜底。
* 新建容器启动失败或 ensure-user 失败时删除该容器，下次重试重新创建；已有容器启动失败不删除。
* 镜像不在本地时先拉取，进度写到 stderr。工具准备在锁外进行，锁内只做离线刷新。

用户正常只需 `agentbox manage .`；在终端中可选择立即创建，或运行 `agentbox exec PATH -- true` 走同一流程，使 grant 错误与镜像拉取发生在终端而非首个非 TTY 会话中（[用户文档](../user/usage.md#登记-workspace)）。

## 6. 生命周期与并发

* 容器长期存在，会话退出不删除，idle 时保持 running；没有自动 GC，用户手动 `agentbox stop`，之后任意会话或 `agentbox exec PATH -- true` 重新启动。
* workspace 只有三种状态：`not created`（已登记，容器尚未创建）、`stopped`、`running`；登记与容器一体。HOME 在 `unmanage` 后可保留，`list` 显示为 `home only`，重新 manage 同一路径时自动复用。
* 同一 workspace 的多个会话同时 `docker exec` 进入同一容器（1:N）；首次创建的 race 由 provisioning 锁处理，不引入 daemon。
* 换容器的维护命令（`grant apply`、`upgrade`、`reset`）均由用户手动触发，有活动会话时拒绝；规则与续做见[升级与迁移](upgrade-and-migration.md#5-维护命令与锁)第 5 节，`grant apply` 的触发条件见 [grant](grants.md#5-digest-与变更)第 5 节。
* 容器在 Agentbox 之外被删除时，会话以非零退出码失败并提示 `agentbox reset`，不自动重建（[升级与迁移](upgrade-and-migration.md#3-环境状态文件)第 3 节）。
* `agentbox unmanage` 删除该 workspace 的全部容器、独有快照、grant 文件、environment state、run 目录、锁文件与登记，HOME 只在确认或 `--delete-home` 时删除。
* workspace 改名或移动后 hash 变化，新路径生成新容器；旧 workspace 用原路径的字面形式或 `unmanage --id` 删除，不自动合并。
* 最后一个容器引用消失后，`docker volume prune --all` 可能删除整卷 `agentbox-homes-v1`。只在 `unmanage` 确认与 `doctor` 中提示此风险，不创建占位容器阻止 prune；备份用 `agentbox export`。
