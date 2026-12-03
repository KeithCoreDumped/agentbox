# 环境升级、状态保留与迁移

agent 可以在容器内 `sudo apt install`、改 `/etc`、写 `/usr/local` 与 `/opt`，这些改动位于容器可写层而不是挂载中。本文描述容器环境的版本模型、维护命令如何换容器而不静默丢失可写层，以及旧版本状态的迁移。命令、确认提示与可观察行为见 [使用](../user/usage.md#升级) 与 [故障排查](../user/troubleshooting.md)。

原则：

* 维护只由用户手动触发，不在安装后、会话前或空闲时自动执行；
* 创建参数变化不丢弃可写层；
* 基础系统换代时不把旧可写层合并到新镜像，只重放可识别的系统改动；
* 会丢失或覆盖数据的步骤先列出影响并确认。

## 1. 环境版本

环境版本写作 `e<epoch>-r<revision>`：

* **epoch** 是基础环境的兼容代。Debian 基础版本、关键 ABI、UID/GID 模型、文件系统布局、挂载架构或权限模型等无法可靠原地迁移的变化提升 epoch，当前值在 `environment/epoch`。
* **revision** 是同一 epoch 内的 helper、组件与配置版本，通过 migration 在现有容器中完成。

revision 只由 GHCR 发布流程分配：同一 epoch 内单调递增，tag 已存在时拒绝发布，不复用、不覆盖。每个发布 revision 附带不可变的环境 manifest（`agentbox-env` 镜像，`FROM scratch`，只含 `/manifest.json`），绑定 epoch、revision、各架构镜像 digest、组件与工具的确定版本、校验值和 migration 链。一个 epoch 的首个 revision 链为空；之后的 revision 必须有从上一个发布 revision 起的完整链。链上每一跳定义在 `environment/migrations/e<epoch>/`，缺省的跳由 `default.json` 模板补齐。发布流程见[镜像](image.md#5-发布)第 5 节。

本地构建的镜像没有 revision，显示为 `unversioned`：可以创建容器，但没有 migration 链，不能原地升级。镜像以 label 记录 epoch、revision、helper 协议号与源 commit。

宿主缓存的 manifest 在 `release/manifest.json`，旁边的 `.image` 记录它绑定的镜像引用与本地镜像 ID。只有版本一致、绑定的镜像 ID 与当前本地镜像相同、且引用为发布的 `agentbox-base` 时才使用，否则视为缺失。env 镜像固定按 `linux/amd64` 拉取：内容与架构无关，而早期发布的 tag 只有该平台。

## 2. 兼容判定

三类版本各管一件事，互不替代：

| 维度 | 来源 | 决定 |
|---|---|---|
| helper 协议 | `auxfiles.ProtocolVersion` | 宿主 CLI 能否驱动镜像或容器内的 `agentbox-exec` |
| 状态 schema | `envstate.SchemaVersion` | CLI 能否读写宿主的环境状态文件 |
| epoch / revision | 镜像 label 与 manifest | 原地迁移还是新建系统环境 |

**helper 协议**覆盖宿主调用 `agentbox-exec` 的全部契约（参数、文件与输出），只在该契约不兼容时递增；HOME 布局、hostname、挂载等创建参数变化不计入。Go 常量是唯一来源：构建时写入镜像 label `io.agentbox.helper-protocol`，CI 让构建出的 helper 自报协议号并与 label 核对。运行时只读比较，不启动探测容器：镜像读 label；容器读状态文件中的已应用协议，创建时取自镜像 label，helper 迁移完成后更新。revision 不参与 helper 兼容判定，因为它主要随上游组件递增。

* 镜像或容器的协议高于 CLI：拒绝一切写操作与会话，提示安装较新的 CLI；
* 镜像低于 CLI：`upgrade` 拉取兼容镜像；
* 容器低于 CLI：`upgrade` 原地替换 helper。低于 `MinRunnableProtocol` 时拒绝会话，否则会话照常并提示升级（缺少的只是新功能，旧行为可用）。

**状态 schema** 当前为 4。schema 2、3 直接读取，下次保存时写为 4；旧 CLI 读到 4 按"新于 CLI"拒绝。schema 1 由 `upgrade` 在维护锁内把原文备份为 `<file>.schema1.backup` 后原子改写，不依赖镜像；在此之前会话拒绝并提示 `upgrade`。无法解析或缺少 schema 的文件视为全新安装之前的格式，拒绝接管且不删除，见 [全新安装迁移](../user/migration/fresh-install.md)。不提供降级迁移。

## 3. 环境状态文件

`environments/<workspace-id>.json`（0600，原子写入）是以下信息的权威来源：active 容器（ID 与 generation）、已应用的 epoch/revision、基础镜像及 digest、已应用 helper 协议，以及未完成维护操作的 journal。Docker label 只用于身份校验与发现，不按发现顺序或最大 generation 选择 active。

* generation 由持久水位分配，失败或清理后不复用。维护成功后状态中只保留新的一代；多代记录只出现在旧版本 CLI 写下的状态中（第 9 节）。
* 容器名固定为 `<project>-<id12>`；替换期间新容器名为 `<project>-<id12>-new`，旧容器删除后改名。run 目录为 `run/<id12>/<serial>`，serial 记在状态与 label `agentbox.run-serial` 中，与容器名无关，因此改名不移动 bind 源。
* 容器内 `container.json` 是派生的展示信息，写入该容器实际已应用的版本与来源（基础镜像或快照），不以当前配置的 tag 冒充。
* active 容器在 Agentbox 之外被删除时不自动重建，也不选用其他容器：会话以非零退出码失败并提示 `agentbox reset`，status 显示环境未知；daemon 错误与身份不符仍是硬错误。此时 `reset` 无可丢失内容，不需确认。

## 4. 统一评估

`container.Evaluate` 被 status、doctor、会话准备与维护规划共用，同一问题给出同一结论。评估只读 inspect、镜像 label、状态文件与锁，不启动容器、不拉取镜像、不写状态；镜像文件检查只对运行中的容器执行。存在阻止使用的问题时 status/doctor 退出非零，只有待升级项时为 0。

每个检测项只指向一个命令：

| 检测项 | 命令 |
|---|---|
| 容器与 grant 不符；宿主 CUDA Toolkit、uv Python 目录、conda prefix、设备 gid、用户 uid 变化；shm/IPC 不符 | `grant apply` |
| 新 revision、新 epoch、helper 协议落后；配置的 unversioned 镜像与已应用的 base 不同；镜像新增文件缺失；旧版本状态 | `upgrade` |
| 容器在外部被删除 | `reset` |
| 未完成的维护 journal | 启动它的命令；未完成的首次创建为 `reset` |

* grant 无效时，所有待处理项只指向修正 grant（`grant check`），因为每个维护命令都会先拒绝无效 grant。
* 已停止容器的 bind 源缺失按阻止报告，文案与启动前预检相同；运行中容器的挂载已生效，不检查。
* hostname 是可延后的显示变化，不单独触发换容器，随下一次必要的替换应用。
* 会话准入：存在任何未完成 journal（含首次创建）、schema 1、协议新于 CLI 或低于可运行下限、评估为阻止时拒绝；其余待处理项只输出一行提示。

## 5. 维护命令与锁

每个 workspace 有维护锁 `locks/<workspace-id>.maintain.lock`：会话从选择容器起持有共享锁直到会话结束，维护命令持有独占锁覆盖规划、状态修改与切换。两者都不阻塞等待：有活动会话时维护命令列出会话后退出，维护进行中会话被拒绝。锁顺序固定为维护锁 → provisioning 锁 → 其他资源锁。手工 `docker exec` 与容器内后台服务不在锁的约束内。

| 命令 | 需求来源 | 容器 | 可写层 |
|---|---|---|---|
| `grant apply` | grant 或宿主派生资源变化 | 只有会话级项（`permission`）变化时不动；否则替换 | 保留（第 7 节） |
| `upgrade` | 新镜像、revision、helper；镜像新增文件；旧版本状态 | 同 epoch 原地迁移，保留容器 ID；跨 epoch 新建 | 同 epoch 保留；跨 epoch 尽力重放（第 8 节） |
| `reset` | 需要干净环境；容器被外部删除；续做首次创建 | 用当前镜像与 grant 新建 | 丢弃 |

共同规则：

* 先完成规划并提出全部确认，再改动任何东西；拒绝时没有任何改动。`--all` 汇总全部 workspace 后统一确认一次，执行时忙碌或失败的 workspace 不影响其余，任一失败则最终退出非零。
* 成功后删除旧容器与不再被引用的快照，不保留旧代，不提供 rollback。不使用挂载传播在运行中追加挂载：需要特权容器，daemon 重启后丢失，也不能处理设备与 GPU。
* 失败或中断时保留旧容器与 journal，重跑同一命令按记录的阶段续做；各命令只续做自己类型的操作，其他类型由 status 指出对应命令。
* 旧容器在新容器就绪前保持原有运行状态，只在 `docker commit` 期间被 daemon 暂停；不用 `--pause=false`，以免快照不一致。
* `upgrade` 先拉取配置的镜像与 env manifest；仓库不可达而镜像已在本地时，使用本地镜像（版本化镜像还要求缓存的 manifest 与之匹配）。规划时固定本地镜像 ID 与 manifest，写入 journal，续做使用 journal 中的目标。journal 固定的镜像 helper 协议低于当前 CLI 时拒绝续做，提示用启动它的 CLI 版本完成。

## 6. 同 epoch 原地迁移

`upgrade` 按 manifest 取得从已应用 revision 到目标 revision 的链；链缺失、目标低于当前、组件版本无法识别时拒绝。每步有 check/apply/verify，类型为 command、component 或 helper：

* 开始前在 journal 中记录源与目标版本、migration 与步骤 ID；journal 为 `in_progress` 或 `failed` 时会话被拒绝。
* 每步完成后记录；续做时已完成的步骤按实际状态复核，不符则重新执行。
* 每一跳的全部步骤完成后才提交该跳的 revision；失败时不推进 revision，也不撤销已发生的文件修改。
* 组件已由用户装成高于发布版本时，列出组件并询问 `Replace?`；拒绝则不提交目标 revision，不静默降级。
* helper 从目标镜像经临时容器取出，校验 sha256，写到同目录临时文件后原子替换，再以自报协议号验证，并清除宿主缓存的协议号。
* 镜像 `image/rootfs` 中容器依赖的文件（profile.d 中的登录 PATH、GPU 容器的 CUDA 链接器配置）缺失时，从当前镜像复制进容器并刷新链接器缓存；环境已是最新时同样执行。

迁移在原容器内完成，apt 包、`/etc`、`/usr/local`、`/opt` 等可写层内容自然保留。Docker 不能修改已有容器的挂载，因此 run 目录仍为旧布局（整体可写挂载）的容器先做一次保留可写层的替换，再继续迁移。

## 7. 保留可写层的替换

`grant apply` 与旧布局迁移通过替换保留可写层：导出 `/tmp`，`docker commit` 旧容器，压平为 base + 1 层，按当前 grant 与宿主资源创建新容器，导入 `/tmp`，删除旧容器并改名。每个阶段写入 journal。

### 7.1 压平

每个 workspace 的镜像要么是 base 本身，要么是 base 加一个快照层，打 tag `agentbox-snapshot:<id12>`。commit 结果经 `docker save` 流式读取：base 层只解析 tar 头，其余层按 OCI 层语义合并为一层，再 `docker load`。实现见 `internal/flatten`，关键约束：

* whiteout 只在目标存在于 base 时保留，否则 overlay 会显示一个 readdir 可见、lstat 为 ENOENT 的条目；opaque 标记同理。
* 在下层 whiteout 或非目录上新建的目录，overlay 不标 opaque；合并后必须合成 opaque 标记，否则 base 中的目录内容会复活。
* 保留属主、权限、xattr（含 `security.capability`）、硬链接、符号链接、设备、FIFO、空目录、超长与非 UTF-8 名称。`user.*` xattr 在 `docker commit` 时已丢失，压平不恢复。
* 指向 base 层文件的硬链接，在 commit 并重启后写传播语义可能与原容器不同；这是 Docker commit/overlay 的行为，压平结果与直接由 commit 镜像启动的容器一致，不做补偿。
* 输出确定：条目顺序固定、丢弃 atime/ctime，同一输入得到同一 diff ID。
* 快照记录 base 层数，base tag 被删除后仍能再次压平。

不用 `docker export | import`（丢失镜像配置，不共享 base），也不用 BuildKit `COPY` 或 `--squash`（整份拷贝，已删除的内容会复活）。

containerd image store（`docker info` 的 driver-type 为 `io.containerd.snapshotter.v1`）不接受缺少 base 层的归档，直接生成附带 base 层的归档；其他存储先省略 base 层，被拒后再附带重试。只有 base 层另写未压缩副本。加载后按存储类型核对 config digest 或 OCI manifest digest，之后使用 daemon 报告的镜像 ID。环境注入的文件（例如 OrbStack 的根证书）随可写层进入快照，不做特殊处理。

**中断接管**：commit 前生成 token 写入 journal，commit 与压平结果都带 label `io.agentbox.operation=<token>`。commit 中被杀后续做时，先等待 daemon 完成被中断的 commit，再接管 workspace 与 token 都匹配的镜像，不重复 commit。

**快照回收**：切换完成后删除本 workspace 中没有任何容器、状态记录或 operation 引用的快照与中间镜像。任一 workspace 的状态文件无法读取时保留无法判定的镜像并报告原因；经典存储拒删仍有子镜像的父镜像时，先删子镜像再重试。回收失败只警告，下次替换重试。

### 7.2 `/tmp` 转移

`/tmp` 常积累大量文件，commit、save、load 的耗时由 daemon 决定，因此 `/tmp` 不进入快照，而是由 helper 直接搬到新容器：

1. 确认前统计 `/tmp`（容器内 `du -x`，已停止的容器为此临时启动再停止）、其他改动（`SizeRw` 减 `/tmp`）、已有快照层与所需宿主临时空间；空间不足时在确认前退出。执行时重新统计并检查空间，数字变化不重复询问。
2. 目标镜像的 `agentbox-exec` 经 run 目录 `rw/` 交付给旧容器，不写入其可写层，也不依赖镜像中的 `tar`；它以 root 把 `/tmp` 打成不压缩 tar，经 `docker exec` stdout 写到宿主 `tmp/<token>/tmp.tar`（目录 0700，文件 0600），fsync 后在 journal 记录大小、sha256、条目数与字节数。socket 与挂载点（含 grant 挂入 `/tmp` 的内容）跳过。
3. 清空旧容器的 `/tmp`（跳过挂载点）后 commit；压平另外丢弃 `/tmp` 的子条目，覆盖清空与 commit 之间新写入的文件。
4. 新容器启动后、接受前，helper 从 stdin 解包到 `/tmp`：不覆盖已有条目；路径解析使用 `openat2` 的 `RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS | RESOLVE_NO_XDEV`，即使归档被篡改也写不出 `/tmp`；无权创建的设备节点（容器丢弃了 MKNOD）跳过并计数。校验条目数与字节数后记录已导入。
5. 完成后删除临时目录；旧容器替换前处于停止状态的，新容器也停止。

失败、SIGINT 或 SIGTERM 时，若 `/tmp` 已清空而新容器尚未接受，把归档导回旧容器并恢复其运行状态，删除新容器与临时目录；导回失败时保留归档，错误给出路径与重跑命令，绝不删除尚未恢复的数据。SIGKILL 后重跑同一命令按 journal 续做，不重复导出或清空。已导入新容器的继续完成切换。

**退回到随 commit 保存**：已停止的旧容器因 bind 源缺失无法启动，且缺失的源全都不在新容器的计划挂载中（本次替换正要去掉它们）时，`/tmp` 无法导出，而是随 commit 保存：确认时 `/tmp` 显示为未知，其他改动按 `SizeRw` 全量计算，执行时不启动旧容器，压平保留 `/tmp`。此时挂载遮蔽检查无法执行，新挂载以 `not checked` 列入确认。续做时若尚未产生归档或开始清空、而旧容器已满足上述条件，同样切换到此路径。缺失的源仍在计划挂载中时维持原报错。

**旧版本 CLI 的 journal**：尚未进入 creating 的替换 journal（旧容器未改动，中间镜像仍含 `/tmp`，固定的镜像可能是较低协议）不续做：规划时忽略它并按配置的镜像重新规划，确认后先删除其中间镜像再执行。已进入 creating 的只能续做，固定镜像协议低于 CLI 时拒绝。旧版本留在系统临时目录的 `agentbox-flatten-*` 没有所有者标识，不自动清理。

### 7.3 挂载遮蔽

替换前检查新增或改变的挂载是否遮住旧容器中的已有内容并确认，规则见 [grant](grants.md#5-digest-与变更)第 5 节；`/tmp` 随 commit 保存时无法检查（第 7.2 节）。挂载本身的合法性见 [grant](grants.md#2-挂载规则)第 2 节。

## 8. 跨 epoch：新系统环境与重放

以下情况由 `upgrade` 新建系统环境：目标 epoch 高于已应用 epoch；版本化与 unversioned 之间切换；配置的 unversioned 镜像与已应用的 base 镜像 ID 不同。新容器从新镜像创建，记录当前宿主资源；HOME、workspace 与 grant 挂载不受影响，`/tmp` 不保留。

不把旧快照层直接放到新 base 上（层变基）：旧层的 `/var/lib/dpkg/status` 会整份覆盖新 base 的，新 base 已删除的包仍登记为已安装、新增的包未登记，且不报错。取而代之的是重放（`internal/replay`）：

* **基线**：base 镜像构建时运行采集脚本，写入 `/usr/share/agentbox/baseline.json`（apt 手动包、dpkg 包与版本、全局 npm 与系统 pip 包、`/usr/local`、`/opt`、`/etc` 文件哈希、`/usr` 中无主文件）。没有基线的旧镜像，用旧 base 起临时容器现场采集；旧 base 按记录的镜像 ID 优先取本地，否则拉取并核对。仍无法取得时不重放任何内容，报告说明原因。
* **采集与过滤**：在旧容器中执行同一脚本并与基线比较，归属按 dpkg 文件清单判定，不用 `docker diff`（替换过的容器以快照而不是 base 为参照）。过滤掉环境注入文件、包管理器副作用与生成物（alternatives、证书包、链接器缓存、账户数据库、npm 命令 wrapper、pip 包内文件、字节码缓存等）、Agentbox 自有路径，以及未修改的 conffile。
* **重放**：在新容器中以 root 执行：apt 按包名安装或卸载，使用新 base 的版本；npm/pip 按记录的版本安装，失败时改装最新版并注明；复制 `/usr/local`、`/opt` 下无主的新增条目。需要网络，受限网络下相应项记为失败并附重跑命令。
* **只报告**：`/etc` 的改动、`/usr` 中的手工文件、`/usr/local` 与 `/opt` 中被改动的 base 文件、非 apt 源安装的 `.deb`、`npm link` 的全局包、被删除的 base 全局包。涉及文件的原件备份到 `migrate/<id12>/<时间戳>/`。
* **报告**分四组：已恢复、已恢复但版本不同、未迁移（含原因和备份位置）、失败（附重跑命令）。

**接受与恢复**：没有失败项时完成切换。有失败项时，只有终端中且不带 `--yes` 时才询问是否仍使用新容器；`--yes` 只回答升级前的确认，不代表接受失败。不接受时恢复：删除新容器及其 run 目录，旧容器保持升级前的运行状态并继续作为 active，清除 operation，重放 journal 标为放弃并连同报告、备份留在宿主；下次 `upgrade` 重新采集、确认并重放。恢复本身记为阶段 `restoring`，每一步幂等，中断后重跑先完成恢复。

**续做**：在给出报告之前被中断时，旧容器、新容器与 journal 都保留，重跑无需再次确认。要复制的文件与新 base 已有文件的划分在首次复制前写入 journal，续做不会把首轮复制的文件当成新 base 的文件，也不重复备份。重放完成（或失败被接受）后、切换完成前被中断时，journal 已标记重放完成，重跑只完成切换。

## 9. 旧版本状态迁移

旧版本 CLI 留下的状态由新 CLI 下的第一次 `upgrade` 迁移，status 指向 `upgrade`：

* 保留的旧代：列出后询问是否删除；拒绝则停止迁移，因为旧代可能含用户数据。
* 未完成的旧 journal：remove 补完删除；rollback 放弃，保留当前容器；recreate/rebuild/reset 删除从未激活的新容器后放弃。
* 旧容器名（`-managed-<id12>-gN`）与按容器名的 run 目录：做一次保留可写层的替换，同时把快照父子链压平为 base + 1 层，之后删除不再引用的旧链。
* 状态 schema 1：见第 2 节。

全新安装之前的状态格式与旧共享 HOME 卷 `agentbox-home-<profile>` 不迁移，见 [全新安装迁移](../user/migration/fresh-install.md)。
