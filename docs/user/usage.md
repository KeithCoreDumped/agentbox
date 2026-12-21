# 使用

## 命令一览

| 命令 | 作用 |
|---|---|
| `agentbox manage [PATH]` | 登记 workspace（默认当前目录），容器在首次使用时创建 |
| `agentbox unmanage [PATH\|--id ID] [--yes] [--delete-home]` | 删除 workspace 的容器、快照、grant 与状态 |
| `agentbox list` | 列出 workspace |
| `agentbox status [PATH] [--details]` | 显示可用性、待处理项和下一步命令 |
| `agentbox exec [PATH] -- CMD` | 在 workspace 容器中运行命令 |
| `agentbox stop [PATH]` | 停止 workspace 容器 |
| `agentbox export [PATH\|--id ID\|--all]` | 把 workspace 归档（或全部 HOME）写到 stdout，容器须已停止 |
| `agentbox import [--replace] [--yes]` | 从 stdin 把归档恢复到原路径 |
| `agentbox grant path\|show\|edit\|check\|apply [PATH\|--all]` | workspace grant |
| `agentbox upgrade [PATH\|--all] [--yes]` | 换到新镜像、环境 revision 或 helper |
| `agentbox reset [PATH] [--yes]` | 以新容器替换当前容器，放弃可写层 |
| `agentbox config path\|show\|edit\|check\|apply` | 全局配置，见 [配置](configuration.md) |
| `agentbox remote check\|sessions\|disconnect` | 容器内 `ssh <name>` 访问 workspace、容器或主机 shell，见 [配置](configuration.md#remote-访问) |
| `agentbox proxy status\|stop` | workspace 网络代理，见 [配置](configuration.md#workspace-网络代理) |
| `agentbox logs [--last\|-f\|--proxy\|ID]` | 执行日志 |
| `agentbox setup` | 建立 shim 链接并写入配置模板 |
| `agentbox pull` | 拉取配置的 base 镜像、环境 manifest，配置了 `[proxy]` 时还拉取代理镜像 |
| `agentbox uninstall [...]` | 分段卸载，见下文 |
| `agentbox doctor` | 只读检查环境健康状况 |
| `agentbox version` | 显示版本 |

所有确认提示统一为 `[y/N]`，默认 N。没有终端又没带 `--yes` 时命令退出 2，并在 stderr 列出将要执行的动作。`--all` 先汇总所有 workspace 的动作，再统一确认一次。因活动会话无法开始维护时，命令列出会话（CLI 名、exec ID、开始时间）后退出。workspace ID 与 exec ID 都显示为 12 位，输入时接受唯一前缀。

## 登记 workspace

在工作目录执行：

```sh
agentbox manage .
```

输出 `Managed <path> (id <12 位 ID>)` 与 grant 路径。容器在首次 claude/codex/grok/agy 或 `agentbox exec` 调用时创建；在终端中 `manage` 会询问 `Create the container now? [y/N]`（默认 N，非交互时不询问）。

登记 `~/.config`、`~/.ssh`、`~/.agy-powerline` 等 HOME 敏感目录或其子目录时，`manage` 和 `doctor` 会提示 workspace 对容器可写。宿主 CLI 运行指向 workspace 的 agy-powerline 或 Claude hook 脚本时，执行的是容器可修改的宿主文件。

首次创建时若 base 镜像不在本地会自动拉取，进度写到 stderr，GUI 或其他后台调用方的首个会话可能因此超时。建议先运行 `agentbox pull`，或在终端回答 y、运行 `agentbox exec . -- true`。

未登记的目录仍运行宿主 CLI。

新建或替换后的 workspace 容器即使以 `sudo` 运行也无法创建字符或块设备节点。以 root 解开含设备节点的 rootfs 归档或运行需要创建设备节点的 `debootstrap` 会失败。FIFO 和 grant 授权的设备仍可用。`/tmp` 迁移遇到无权创建的设备节点时，会跳过这些条目并报告数量。

## grant

grant 是每个 workspace 的授权文件，记录额外挂载、设备、GPU、网络模式、uv/conda 共享等。需要额外挂载或设备时，在首次运行前编辑：

```sh
agentbox grant edit .     # 编辑，退出后会询问是否立即应用
agentbox grant path .     # 显示文件路径
agentbox grant check .    # 校验
agentbox grant show .     # 显示内容
```

`permission`、`gpu`、`shm_size`、`cuda`、`uv`、`conda`、`network`、`mac_address`、`hostname` 等顶层键须写在所有 TOML 表之前。`mac_address` 与 `hostname` 用于机器绑定的 license，见[配置](configuration.md#机器绑定的-licensemac-地址与-hostname)：只改 `mac_address` 时 `grant apply` 原地重连网络，不换容器。其中 `permission = "full"`（默认）或 `"ask"` 控制 Claude、Codex、Grok、Agy 的起始审批默认，每次会话直接读取，无需 `grant apply`。`full` 下 Claude 会话还会带上 `CLAUDE_CODE_EVEN_MORE_DANGEROUSLY_SKIP_PERMISSIONS=1`（Claude Code 2.1.311 起支持），bypass 模式下 `rm` / `rmdir` 删除关键路径不再确认，无人值守会话的 subagent 不会因此卡住；宿主将该变量设为空值即可关闭。WSL2 上的容器需由 v2.11.2 或更高版本新建或替换后才生效，旧容器运行一次 `agentbox reset`。已有容器的 grant 或宿主派生资源（CUDA Toolkit、uv 托管 Python 目录、conda prefix 等）变化后运行 `agentbox grant apply`：保存当前可写层后换容器。新挂载遮蔽容器中已有文件时，会列出路径并询问 `Continue? [y/N]`；被遮住的文件仍保留，去掉挂载后可见。检查需要启动旧容器，旧容器无法启动（如挂载目录已被删除）时无法检查，新挂载会标为 `not checked` 列出，确认后照常替换。保存可写层前会列出 `/tmp`、其他改动、已有快照层的大小与所需宿主临时空间，并询问 `Continue? [y/N]`；空间不足时直接退出，不做改动。`/tmp` 不进入保存的镜像，而是原样搬到新容器中，大量临时文件不再拖慢 commit 与 save。每次保存的改动直接作为一层叠在基础镜像之上，新容器立即从中创建；保存层超过 4 层时，这次替换先把它们合并为 1 层（需要重新读写全部已保存改动，耗时与所需临时空间都更多，确认提示会注明）。容器自创建以来除 `/tmp` 外没有任何改动时跳过保存，新容器沿用原镜像，输出 `skipping docker commit`；无法确认没有改动（如旧镜像的容器内辅助程序不支持检查）时照常保存。搬运 `/tmp` 期间新写入、已随保存层进入新容器的条目不会被导出的旧副本覆盖，输出会报告保留的条目数。`agentbox status --details` 的 `Saved changes` 一行显示保存层数与总大小。

## 状态与列表

* `agentbox status` 显示可用性、待处理项和下一步命令，`--details` 展开版本、挂载、HOME 卷与子路径。未完成的维护操作由 status 显示阶段、原因和恢复命令。
* `agentbox list` 每个 workspace 一行（`WORKSPACE  ID  STATE  ENV  HOME  NOTE`），状态为 `not created`、`stopped`、`running` 或 `home only`。NOTE 中 `stale-mac`、`network-detached` 表示容器 MAC 与 grant 的 `mac_address` 不符或容器未连上网络，运行 `agentbox grant apply` 原地修复。
* `agentbox doctor` 只读检查全局环境和全部 managed workspace，诊断过程不启动容器。CLI 更新后手动运行 doctor，不自动迁移。

## 升级

新镜像、环境 revision 或 helper 更新用 `agentbox upgrade`，upgrade 自动拉取所需镜像与 manifest。

* 同一 epoch 的组件迁移在原容器内完成，保留容器 ID。迁移会覆盖用户安装的更高版本组件时列出组件并询问 `Replace? [y/N]`。
* 跨 epoch 或从 unversioned 切换到发布环境时以新镜像创建容器，执行前询问 `Continue? [y/N]`；HOME、workspace 与 grant 挂载不受影响。跨 epoch 时会尝试在新容器中重放旧容器的系统级改动，见下文。
* 新挂载遮蔽已有文件时列出路径并询问 `Continue? [y/N]`；无法检查的路径标为 `not checked`。
* 非交互时须加 `--yes`，否则退出 2 并列出动作。

`agentbox upgrade --all` 先汇总所有 workspace 的动作并统一确认一次，再逐个升级；忙碌或失败的 workspace 不影响后续处理，任何失败都会令最终退出码非零。

### 跨 epoch 重放

跨 epoch upgrade 采集旧容器相对其 base 镜像的系统级改动，确认后在新容器中重放：

* apt 手动安装与卸载的包按包名重放（使用新 base 的版本）；
* 全局 npm 与系统 pip 的包按记录的版本安装，失败时改装最新版本并在报告中注明；
* `/usr/local`、`/opt` 下不属于任何 dpkg 包的文件复制到新容器。

被修改的 `/etc` 文件、`/usr` 等系统路径下的手工文件、非 apt 源安装的 `.deb` 包不迁移，只列出，并把原文件备份到宿主 `~/.local/state/agentbox/migrate/<id12>/<时间戳>/`。HOME 中的内容（`~/.local`、`pip --user`、conda 环境、uv 数据等）原样保留。

重放后报告分为已恢复、已恢复但版本不同、未迁移（含原因和备份位置）、失败（附可重跑的命令）四组：

* 没有失败项时完成升级，删除旧容器。
* 有失败项、在终端中且没带 `--yes` 时询问 `N system changes failed to replay. Use the new container anyway? [y/N]`。回答 y 完成升级，失败项的重跑命令保留在报告中，可用 `agentbox exec` 在新容器中执行；回答 N 则恢复。
* 有失败项且没有终端，或带了 `--yes`，一律恢复，不询问。`--yes` 只回答升级前的确认，不代表接受失败。
* 恢复：删除新容器，旧容器保持升级前的状态并继续使用，备份目录和报告留在宿主。可以在旧容器中修复（或撤销）这些改动后重跑 `agentbox upgrade`。

重放中途被中断时，重跑 `agentbox upgrade` 按记录续做，无需再次确认。

## 重建与重启

* `agentbox reset [PATH]` 用当前镜像和 grant 新建容器，放弃旧可写层，经 `[y/N]` 确认（容器已不存在时不确认）；HOME、workspace 和 grant 数据保留。
* `grant apply`、`upgrade`、`reset` 成功后都删除旧容器和不再引用的快照，不保留旧代，也没有回滚。失败时旧容器保留，重试同一维护命令即可续做。
* 保存可写层时 Ctrl-C 或失败，旧容器的 `/tmp` 与运行状态会恢复。临时文件放在 `~/.local/state/agentbox/tmp/` 下，完成或恢复后删除；`/tmp` 无法导回时保留归档，错误信息给出路径和重跑命令。
* 容器在 Agentbox 之外被删除时，会话失败并提示运行 `agentbox reset`。
* 重启容器：`agentbox stop` 后开始任意会话，或运行 `agentbox exec . -- true`。

## HOME 与会话历史

每个 managed workspace 的 Claude / Codex / Grok / Agy 历史写在 Docker volume `agentbox-homes-v1` 的独立子目录里，`status --details` 显示卷名与子路径。HOME 中会留下空的挂载点目录，由 Agentbox 以你的用户预先建立，下次创建容器时还会重建，不影响使用。`agy` 使用 OAuth 登录时，凭证只在会话期间临时投递进容器并在退出后尽力清理，不持久化在 HOME 中；详见 [配置](configuration.md#antigravity-cliagy)。

最后一个容器删除后，`docker volume prune --all` 仍可能删掉全部历史。

## 取消登记

`agentbox unmanage [PATH|--id ID]` 删除该 workspace 的全部容器、快照、grant、状态与登记。

* HOME 默认保留，只在确认 `Also delete HOME? [y/N]` 或带 `--delete-home` 时删除；`--yes` 跳过确认但不包含 `--delete-home`。
* 有活动会话时列出会话并拒绝；有未完成的维护操作时拒绝（创建失败的 workspace 可以直接 unmanage）。
* 保留的 HOME 在 `agentbox list` 中显示为 `home only`，重新 `manage` 同一路径时自动复用。
* 路径已移动或删除时用 `unmanage --id`（12 位 ID 或唯一前缀）。

## 备份与恢复

先停止相关容器（`agentbox stop`）。

```sh
agentbox export . > ws.tar         # 单个 workspace：HOME、grant 与原路径和 ID
agentbox export --all > all.tar    # 整卷 HOME 及全部 grant
agentbox import < ws.tar           # 只导入到原路径，未登记时一并登记
```

已有 HOME 时 import 拒绝。`agentbox import --replace` 经确认后整份替换已停止 workspace 的 HOME，归档中没有的旧文件会消失，不合并。不支持导入到其他路径。

## 日志

```sh
agentbox logs --last       # 最近一次调用
agentbox logs <exec-id>    # 某次调用的详情，接受前缀
agentbox logs -f           # 跟随 GUI 等后台调用
agentbox logs --proxy -f   # 代理 sidecar 与 keeper 日志
```

## 卸载

`agentbox uninstall` 分段执行，后面的段只在前一段选中后出现：

| 段 | 删除内容 | 终端询问 | 非交互参数 |
|---|---|---|---|
| 1. 程序本体 | shim 目录 `~/.local/lib/agentbox`、代理 sidecar 与 keeper（以及没有 workspace 容器使用时的代理网络）、uv 共享缓存的 FUSE 挂载（确实挂载时），最后删除二进制自身 | `Uninstall Agentbox?` | `--yes` |
| 2. workspace | 对所有 workspace 执行 unmanage，并删除 `~/.local/state/agentbox`、`~/.local/share/agentbox`、`~/.cache/agentbox` | `Also remove N workspaces?` | `--workspaces` |
| 2a. HOME | `agentbox-homes-v1` 卷（只在 HOME 全部删除时删除），询问前给出 `agentbox export --all` 备份命令；旧共享卷 `agentbox-home-*` 单独询问 | `Also delete every workspace HOME?` | `--delete-home` |
| 3. 镜像 | `agentbox-base:*`、`agentbox-env:*`、快照镜像与代理镜像 | `Also remove these images?` | `--images` |
| 4. 配置 | `~/.config/agentbox` | `Also delete ~/.config/agentbox?` | `--delete-config` |

* 只卸载程序（第 1 段）时，workspace、HOME、镜像、状态与配置都保留，重新安装后 workspace 可直接使用，未完成的维护操作仍可续做。
* `--delete-home` 与 `--images` 需要同时带 `--workspaces`，否则非交互时退出 2。`--yes` 只执行第 1 段，不删除任何数据。
* `--dry-run` 按段列出全部动作及其启用方式，不做任何改动，退出 0。
* 有活动会话时任何一段都拒绝执行；未完成的维护操作只在选中第 2 段时阻塞。
* 删除镜像不连带删除未列入动作的无 tag 父镜像；结束后可用 `docker image ls --filter dangling=true` 自行检查。
* shell rc 不自动修改，只打印需要手动删除的 PATH 行。
