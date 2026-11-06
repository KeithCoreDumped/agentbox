# Agentbox

> **Agentbox is a workspace-aware CLI-to-container runtime for coding agents.**

设计文档已按主题拆分到 `docs/design/`,从 `00-overview.md` 开始阅读:

| 文件 | 内容 |
|---|---|
| [00-overview.md](docs/design/00-overview.md) | 定位、边界、平台、架构、MVP 验收、开发顺序、已知限制 |
| [01-shim-and-routing.md](docs/design/01-shim-and-routing.md) | shim 机制、host passthrough、递归护栏、routing 判定、版本探测 |
| [02-workspace-and-container.md](docs/design/02-workspace-and-container.md) | workspace 规范化、容器身份、镜像、provisioning、文件系统、凭据、审批默认、profile |
| [03-session-execution.md](docs/design/03-session-execution.md) | docker exec 调用、env 转发、退出码、取消与 reaper、错误行为 |
| [04-host-state-and-logging.md](docs/design/04-host-state-and-logging.md) | host 侧状态布局、锁、执行日志与隐私 |
| [05-aionui-integration.md](docs/design/05-aionui-integration.md) | 对 AionUI/AionCore 的实测结论及其对设计的约束 |

进行中的实施计划放在 `docs/plans/`,例如 [260927-cli-permission.md](docs/plans/260927-cli-permission.md)(managed 会话审批默认)、[260927-retain-states.md](docs/plans/260927-retain-states.md)(容器环境升级与状态保留)、[260927-workspace-cli-home.md](docs/plans/260927-workspace-cli-home.md)(按 workspace 隔离容器 CLI HOME)、[261006-workspace-hostname.md](docs/plans/261006-workspace-hostname.md)(按 workspace 打标的容器 hostname)、[260926-workspace-grants.md](docs/plans/260926-workspace-grants.md)(workspace grants 与容器内 sudo)、[260925-agent-config-passthrough.md](docs/plans/260925-agent-config-passthrough.md)(Claude/Codex 配置与附属文件透传)、[260926-grok-build.md](docs/plans/260926-grok-build.md)(Grok Build 与 Claude / Codex 对齐)、[260926-image-toolchain.md](docs/plans/260926-image-toolchain.md)(managed 镜像补齐常用工具)。

统一检查、诊断与迁移的后续方案见 [261007-unified-maintenance.md](docs/plans/261007-unified-maintenance.md)（待实施）。

全量 GPU 授权计划见 [261022-gpu-grant.md](docs/plans/261022-gpu-grant.md)（已实现 `gpu = true` 共享全部 GPU；managed 单卡 CUDA 计算、开关新代、关闭后撤销与回滚已验证；其余实机项见计划）。

rootless Docker 部署适配见 [261022-rootless-deployment.md](docs/plans/261022-rootless-deployment.md)（已实现本机自有 rootless daemon 支持；rootful 与远端 rootless managed 生命周期验收已通过，认证 Claude/Codex/Grok 会话已验证，AionCore 实际集成暂缓）。

本版本不接管旧格式容器或状态。全新安装步骤见 [docs/install-fresh.md](docs/install-fresh.md)。

实现者应先读 `00`,再按 `00` 第 8 节的开发顺序逐个模块阅读对应文档。

## 安装

发布版 CLI 位于公开仓库 [agentbox-releases](https://github.com/KeithCoreDumped/agentbox-releases)，安装或更新：

```bash
curl -fsSL https://github.com/KeithCoreDumped/agentbox-releases/releases/latest/download/install.sh | sh
```

需要代理时设置 `https_proxy`，或 `curl -x URL ... | sh -s -- --proxy URL`；`--version vX.Y.Z` 安装指定版本，`--bin-dir` 改变安装目录（默认 `~/.local/bin`）。无法访问 GitHub 的主机先在别处下载 `agentbox_<os>_<arch>.tar.gz`、`SHA256SUMS` 和 `install.sh`，复制到同一目录后运行 `sh install.sh --archive agentbox_linux_amd64.tar.gz`。脚本校验 SHA-256 后运行 `agentbox setup`。

版本号 `vE.R.P` 对应环境 `eE-rR`：主版本是 compat epoch（升级后已有 workspace 需 `agentbox upgrade --all`，经确认后以新镜像创建容器、不保留旧可写层），次版本是环境 revision（`agentbox upgrade`），修订号只更新 CLI。发布版 CLI 默认使用对应的 `agentbox-base:eE-rR`，源码构建默认 `:dev`。维护者在 main 的镜像发布完成后打 `vE.R.0` tag（tag 不构建镜像）；`vE.R.P-alpha.N`、`-beta.N`、`-rc.N` 发布为预发布版本，默认安装不会取到，用 `--version` 指定后测试，通过后在同一提交打正式 tag。`release` workflow 校验 epoch、镜像与 helper 协议后发布；发布仓库须至少有一个提交，私有仓库须配置 `RELEASES_TOKEN`。

从源码安装用 `make install`。

## 使用

`agentbox setup`（安装脚本与 `make install` 最后调用）在 shim 目录建立链接，并在首次安装时生成注释形式的全局配置模板；再次安装不会覆盖已编辑的配置。用 `agentbox config edit` 编辑（退出后自动 check），或用 `agentbox config path` 查看路径、手动编辑后运行 `agentbox config check`。`agentbox config show` 会显示生效配置及默认值或文件来源。

在工作目录执行 `agentbox manage .` 会登记 workspace 并生成 grant 模板，输出 `Managed <path> (id <12 位 ID>)` 与 grant 路径。容器在首次 claude/codex/grok 或 `agentbox exec` 调用时创建；在终端中 `manage` 会询问 `Create the container now? [y/N]`（默认 N，非交互时不询问）。首次创建时若 base 镜像不在本地会自动拉取，进度写到 stderr，GUI 首个会话可能因此超时，建议先运行 `agentbox pull`（拉取配置的 base 镜像、环境 manifest 与启用时的 proxy 镜像），或在终端回答 y、运行 `agentbox exec . -- true`。需要额外挂载或设备时，在首次运行前编辑 grant（`agentbox grant edit .`）。已有容器的 grant 或宿主派生资源变化需运行 `agentbox grant apply`（保存当前可写层后换容器）。新镜像、环境 revision 或 helper 更新用 `agentbox upgrade`。`agentbox status` 显示可用性、待处理项和下一步命令，`--details` 展开版本、挂载与 HOME。`agentbox list` 每个 workspace 一行（`WORKSPACE  ID  STATE  ENV  HOME  NOTE`），状态为 `not created`、`stopped`、`running` 或 `home only`。`agentbox doctor` 只读检查全局环境和全部 managed workspace，诊断过程不启动容器。CLI 更新后手动运行 doctor，不自动迁移。

`agentbox upgrade --all` 先汇总所有 workspace 的动作并统一确认一次，再逐个升级，忙碌或失败的 workspace 不影响后续处理；任何失败都会令最终退出码非零。upgrade 自动拉取所需镜像与 manifest。同一 epoch 的组件迁移在原容器内完成，保留容器 ID；跨 epoch 或 unversioned 切换到发布环境时以新镜像创建容器，旧可写层不合并，执行前询问 `Continue? [y/N]`；新挂载遮蔽已有文件时列出路径并询问 `Continue? [y/N]`；迁移会覆盖用户安装的更高版本组件时列出组件并询问 `Replace? [y/N]`。非交互时须加 `--yes`，否则退出 2 并列出动作。

`agentbox reset [PATH]` 用当前镜像和 grant 新建容器，放弃旧可写层，经 `[y/N]` 确认（容器已不存在时不确认）；HOME、workspace 和 grant 数据保留。`grant apply`、`upgrade`、`reset` 成功后都删除旧容器和不再引用的快照，不保留旧代，也没有回滚。容器在 Agentbox 之外被删除时，会话失败并提示运行 `agentbox reset`。未完成维护由 status 显示阶段、原因和恢复命令；失败时旧容器保留，重试同一维护命令即可续做。重启容器用 `agentbox stop` 后任意会话或 `agentbox exec . -- true`。

managed 会话遇到配置错误会以状态码 95 退出，并提示 `agentbox config check` 或 `agentbox status --details`。未登记的目录仍运行宿主 CLI。用 `agentbox logs --last` 查看最近调用，`agentbox logs <exec-id>` 查看详情，`agentbox logs -f` 跟随 AionUI 等后台调用。

每个 managed workspace 的 Claude / Codex / Grok 历史写在 Docker volume `agentbox-homes-v1` 的独立子目录里。`agentbox unmanage [PATH|--id ID]` 删除该 workspace 的全部容器、快照、grant、状态与登记，HOME 默认保留，只在确认 `Also delete HOME? [y/N]` 或带 `--delete-home` 时删除；`--yes` 跳过确认但不包含 `--delete-home`，没有终端又没带 `--yes` 时退出 2 并列出动作。保留的 HOME 在 `agentbox list` 中显示为 `home only`，重新 `manage` 同一路径时自动复用；路径已移动或删除时用 `unmanage --id`（12 位 ID 或唯一前缀）。HOME 中会留下空的挂载点目录，由 Agentbox 以你的用户预先建立、下次 create 还会重建，不影响使用。`status --details` 显示卷名与子路径。旧共享 profile 卷不迁移，需保留或导出其数据后按 fresh install 文档处理。确认无需旧历史后，先用 `docker ps -a --filter volume=agentbox-home-<profile>` 确认没有容器引用，再运行 `docker volume rm agentbox-home-<profile>`；见 [清理步骤](docs/plans/260927-workspace-cli-home.md#5-旧共享卷清理未发布版本)。先停止相关容器；备份单个 workspace 用 `agentbox export [PATH|--id ID] > ws.tar`（含 HOME、grant 与原路径和 ID），整卷及全部 grant 用 `agentbox export --all > all.tar`。`agentbox import < ws.tar` 只导入到原路径，未登记时一并登记；已有 HOME 时拒绝，`agentbox import --replace` 经确认后整份替换已停止 workspace 的 HOME，归档中没有的旧文件会消失，不合并。最后一个容器删除后，`docker volume prune --all` 仍可能删掉全部历史。`agentbox uninstall` 对全部 workspace 执行 unmanage（HOME 统一确认一次，全部删除时才删除 `agentbox-homes-v1` 卷），删除代理组件、Agentbox 镜像、宿主状态与二进制；旧共享卷 `agentbox-home-*` 与 `~/.config/agentbox` 分别确认；shell rc 不自动修改，只打印需要手动删除的 PATH 行。

managed 容器的 hostname 是 `managed-<project>`(非 default profile 时为 `managed-<project>-<profile>`)。在 statusline 里加一个显示 hostname 的部件，宿主会话显示真实主机名，managed 会话显示 `managed-<project>`，两边用同一份配置。此前创建的容器在 `list` / `status --details` / `doctor` 中标 `stale-hostname`，随下一次必要的换容器生效，不单独触发换容器。

* Claude(ccstatusline):在 ccstatusline TUI 中添加 Custom Command 部件，命令填 `hostname`;或在宿主 `~/.config/ccstatusline/settings.json` 的部件列表中加入 `{ "id": "9", "type": "custom-command", "commandPath": "hostname", "color": "red" }`(`id` 取未占用的值)。下次 exec 时自动复制进容器。
* Codex:宿主 `~/.codex/config.toml` 的 `tui.status_line` 中加入内置条目 `"hostname"`,例如 `status_line = ["hostname", "model-with-reasoning", "context-used"]`(放在 `[tui]` 下)。
* Grok:宿主 `~/.grok/config.toml` 中设置命令型 status line。命令型可能替换 builtin 部件，加入前请确认:
  ```toml
  [ui.status_line]
  type = "command"
  command = "hostname"
  ```

## Python 镜像源与 conda

Linux managed 调用会刷新宿主 uv/pip 的镜像源配置，生成文件经 `/etc/uv/uv.toml` 和 `/etc/pip.conf` 读取；宿主配置改变后下一次调用生效。含凭据的 uv/pip URL 会被省略，由 doctor 报告；宿主目录类设置（uv `cache-dir`、`python-install-dir`、`tool-dir`、`tool-bin-dir`）与本地路径 `find-links` 也不写入，doctor 只列键名。宿主配置文件无法解析时保留上一次生成的文件并警告，doctor 报错。不转发宿主代理设置。未启用缓存复用时，容器内 uv 使用 workspace HOME 中的私有缓存。macOS 不注入这些宿主配置。

需要复用宿主 uv 缓存时，在 workspace grant 的所有 TOML 表之前添加 `uv = true`，再运行 `agentbox grant apply .`。本功能只支持 Linux rootless Docker，需要宿主已安装 uv（没有时 grant 校验、创建与 grant apply 报错；已有容器的宿主随后移除 uv 时 doctor 报错），以及宿主已有 `/dev/fuse`、`fuse-overlayfs`、`fusermount3`，Docker ≥ 25，且缓存所在父挂载支持向 rootless daemon 传播子挂载。宿主缓存只读复用，新内容写入同一用户跨 workspace 共享的私有层；容器缓存路径固定为 `/opt/agentbox/cache/uv/merged`。宿主缓存更新可直接可见，失效挂载在下一次 managed 调用恢复。不可用时会话记录 `uv-cache-unavailable`，doctor 报错，uv 访问缓存失败。rootful Docker 拒绝 `uv = true`，macOS 不支持。

宿主缓存应位于 workspace 之外，也不要通过其他 grant 将原目录暴露为可写。uv 的部分缓存元数据含绝对 archive 路径；若原目录另有可写入口，uv 可能沿该路径操作，联合视图的只读 lower 无法保护这个额外入口。

`uv = true` 同时启用真实硬链接（本次验收版本为 uv 0.9.7）：镜像内启动器拦截链接请求，由宿主用户代办在真实文件系统上建立链接。可链接目标为 workspace、grant 中同路径的 rw 挂载及该容器 HOME volume；目标与缓存须位于同一文件系统/dataset，且宿主用户与容器均有相应权限。范围外（如 `/tmp`）、跨文件系统、archive 不一致或权限不足时，uv 退回复制并提示；绕过启动器直接运行映射的 uv 也会复制。`uvx`、`uv run --with` 在缓存中的临时环境经 copy-up 完整复制到 upper。

代办、socket 或 seccomp listener 不可用时 uv 报错；managed 调用记录 `uv-link-unavailable`，不使用 uv 的会话可继续，doctor 给出原因与恢复步骤。下一次 managed 调用尝试恢复代办。启动器设置 `no_new_privs`，因此 `uv run sudo …` 无法提权；uv 退出后脱离其进程树继续运行的进程，其 `link`/`linkat` 返回 `ENOSYS`。helper 协议已升至 5（新增解释器安装转交），**所有已有容器（包括未启用 uv 共享缓存的容器）须先运行 `agentbox upgrade` 更新 helper**，否则 managed 调用被阻断。

doctor 的 upper 占用按块统计，包含与 venv 硬链接共享的块，不能与 venv 占用简单相加。

私有写入层没有容量上限，可在容器内运行 `uv cache prune` 或 `uv cache clean 包名`；清理只影响该用户的联合视图，重挂时恢复被遮蔽的宿主条目。uv 0.9.7 不带包名的全量 `uv cache clean` 最后尝试删除缓存根目录，会因父目录只读报 EROFS；使用按包清理。

若宿主清理 archive 后安装报缓存目录不存在，清掉对应包的失效引用，再重试原安装或同步命令。例如在 workspace 中运行：

```sh
agentbox exec . -- uv cache clean requests
# 随后重试原来的安装或同步命令
```

需要可用的包源或本地 wheel；离线且原包已不存在时无法恢复。此操作不修改宿主共享缓存，但影响该用户所有已授权 workspace 的联合视图，应等待其他 uv 任务结束再执行。宿主 lower 中的失效引用仍在；再次清理私有层并重挂后若重现，可重复上述步骤，或由缓存维护者修复 lower。

宿主缓存位置改变后重挂并删除旧写入层。撤销 `uv = true` 后运行 `agentbox grant apply .`。不可用时会卸载旧视图；若旧挂载无法卸载，则拒绝本次 managed 调用，恢复依赖或卸载权限后重试。`agentbox uninstall` 会卸载联合视图；手动卸载运行 `fusermount3 -u "${XDG_CACHE_HOME:-$HOME/.cache}/agentbox/uv/mnt/merged"`。正式产品的完整实机验收尚未完成，详见 [计划](docs/plans/261025-uv-shared-cache.md)。

`uv = true` 还会把宿主 uv 托管 Python 目录（宿主 `uv python dir` 的结果，受宿主 `UV_PYTHON_INSTALL_DIR`、`XDG_DATA_HOME` 影响，默认 `~/.local/share/uv/python`）以同路径**只读**挂载进容器，位于 HOME 下时嵌套在 HOME volume 中。因此以宿主托管 Python 创建的 venv 在宿主与容器中都能直接运行，反之亦然。该目录在每次创建容器（首次创建、grant apply 换容器、reset）时解析，不存在时以宿主用户创建，记录在容器 label `agentbox.uv-python` 中，不计入 grant digest；之后宿主目录改变时 `agentbox status` 与 doctor 提示运行 `agentbox grant apply`，记录的目录被删除时 managed 调用报错，doctor 报 error。本功能之前创建的 `uv = true` 容器同样需要 `agentbox grant apply` 才获得该挂载；若容器 HOME 中同一路径已有容器自己安装的解释器，grant apply 会列出被遮蔽的路径并询问 `Continue? [y/N]`（非交互时需 `--yes`）。宿主目录不是容器 uv 的默认目录时，创建容器时设置 `UV_PYTHON_INSTALL_DIR` 为该目录（uv 配置文件没有对应的键），容器 uv 因此能发现其中的解释器；默认目录时不设置，换容器时也会清除旧值。本功能之前创建、该变量与记录不符的容器不会自动迁移，status 与 doctor 提示 `agentbox grant apply`。目录与 workspace、grant 或 agentbox 自身挂载重叠时拒绝创建容器，不要把 `UV_PYTHON_INSTALL_DIR` 长期指向 workspace 内。

容器内显式运行的 `uv python install <版本>…` 与 `uv python upgrade <版本>…` 转交宿主：由宿主链接代办以宿主 uv、宿主镜像源与代理（取自最近一次 managed 调用时的宿主环境：`HTTP(S)_PROXY`、`ALL_PROXY`、`NO_PROXY`、`SSL_CERT_FILE`、`UV_PYTHON_INSTALL_MIRROR` 等白名单变量，以及宿主 uv 配置；完整列表见 [uv 共享缓存](docs/plans/261025-uv-shared-cache.md) 第 4.7 节）安装到上述宿主目录，挂载内立即可见，输出与退出码转发回容器。每次 1–4 个版本，形如 `3.12`、`3.12.13`、`cpython-3.12.13` 或 `cpython-3.12.13-linux-x86_64-gnu`，不接受路径或 URL。uv 的选项写在子命令前后都能识别：`-q`、`-v`、`--no-progress`、`--color` 接受但不影响宿主输出，`--directory`、`--project` 只用于查找版本文件；改变写入位置、覆盖行为、下载来源或宿主 uv 配置的选项（如 `--force`、`--default`、`--reinstall`、`--install-dir`、`--mirror`、`--cache-dir`、`--config-file`、`--offline`）以及不认识的选项在容器内拒绝，需要时请在宿主执行。不带版本的 `uv python install` 在容器内按 uv 的规则读取 `UV_PYTHON` 或最近的 `.python-versions`/`.python-version`（从当前目录或 `--directory`/`--project` 向上查找，最后是 `~/.config/uv` 中的同名文件），再把其中的版本转交；找不到时拒绝并提示指定版本（uv 本身此时会安装最新版本）。不带版本的 `uv python upgrade`（升级全部）拒绝，请列出版本。宿主 uv 按其默认在宿主 Python 可执行入口目录（通常 `~/.local/bin`）写入 `python3.x` 等入口，与在宿主直接执行该命令相同。同一用户同时只执行一个安装，其余排队；中断容器内命令（Ctrl-C）会结束宿主上的安装进程。转发给容器的输出最多 1 MiB，每次请求记录在代办日志中，doctor 汇总最近的失败。`uv python uninstall` 无论带什么选项都在容器内拒绝，请在宿主执行，以免删除宿主 venv 正在使用的解释器。`uv venv`、`uv sync`、`uv run` 需要宿主没有的版本而隐式下载时，会因目录只读失败（报错中没有额外提示），先运行 `uv python install <版本>`。宿主与容器的系统 Python 不同；如希望两端总选中同一托管解释器，可在宿主 uv 配置中设置 `python-preference = "only-managed"`（Agentbox 不默认设置）。

doctor 检查 workspace 根目录下每个 `.venv*` 的 `pyvenv.cfg` 与 `bin/python`，报告解释器在宿主和容器中能否启动（容器停止时只能判断位于宿主托管目录或 workspace 内的解释器）；doctor 不修改 venv。两端不能通用时可：

* 以托管 Python 重建：`uv python install 3.12`，`uv venv --python 3.12 .venv`，再 `uv sync`；有共享缓存硬链接时不重新下载。没有锁文件时先 `uv pip freeze > requirements.txt`，重建后 `uv pip install -r requirements.txt`。
* 同一 minor 版本改写解释器指向（保留已安装的包），在宿主执行：

  ```sh
  uv python install 3.12
  new=$(uv python find --managed-python 3.12)
  ln -sfn "$new" .venv/bin/python
  sed -i "s|^home = .*|home = $(dirname "$new")|" .venv/pyvenv.cfg
  ```

  补丁版本可能随之改变（例如 3.12.9 变为 3.12.13），`pyvenv.cfg` 中的 `version_info` 不会自动更新，结果不保证与原环境逐位一致；改写后用 `uv pip check` 检查。

容器内从源码编译的扩展（镜像 gcc 14 需要 `GLIBCXX_3.4.33`，glibc 2.41 高于 Ubuntu 24.04 宿主的 2.39）可能无法在宿主导入，集中于 flash-attn、apex 等 GPU 扩展；需在宿主重建该环境或重装该包。运行时 JIT 产物位于各自 HOME 的缓存中，不受影响。

也可手动把 Python 装在 workspace 内（不默认使用）：在宿主执行 `UV_PYTHON_INSTALL_DIR="$PWD/.venv-python" uv python install 3.12`，再以其中的解释器创建 venv，并把 `.venv-python` 加入 `.gitignore`。这样每个 workspace、每个版本各占一份完整解释器，也不能与缓存硬链接共享。宿主托管 Python 共享与解释器安装转交目前只有本地自动检查，实机验收尚未执行，详见 [计划](docs/plans/261029-workspace-venv-interpreter.md)。

需要复用宿主 conda 时，在 workspace grant 的所有 TOML 表之前添加 `conda = true`，再运行 `agentbox grant apply .`。prefix 和现存包缓存以同路径只读挂载，conda 与宿主版本一致；新环境位于容器 HOME 的 `~/.conda/envs`，新包位于 `~/.cache/agentbox/conda-pkgs`。支持 `conda create --offline` 复用已有包；跨挂载点会复制文件，环境本身仍占空间。建议环境内使用 `uv pip`。

conda grant 会暴露只读 base 和 prefix 内的环境；conda 会合并多个配置源的 `envs_dirs`，prefix 下的宿主环境很可能可按名字激活（只读，待实机确认）。宿主 `.condarc` 中 `proxy_servers`、本地路径的 `ssl_verify` 与 channel、携带凭据的 channel 与 `channel_alias` 不写入，doctor 以 omitted 列出。宿主用户目录 `~/.conda/envs` 中的环境不共享。`conda init` 会改写容器 HOME 的 shell rc；按需启用。prefix 和缓存挂载路径不能是 `/`、`/usr`、`/usr/local`、`/opt`、`/home`、HOME 本身，也不能与其他 agentbox 挂载重叠。prefix 在创建容器时固定，丢失时 managed 调用报错并给出恢复步骤，不会改用其他 conda；原地重装 prefix 后需按 doctor 提示运行 `agentbox grant apply`，新增的缓存目录不会自动挂载。关闭 grant 后也需要运行 `agentbox grant apply`；macOS 拒绝 conda grant。

## rootless Docker 与 NVIDIA GPU

本机自有 rootless Docker 使用容器 `0:0` 映射宿主用户，workspace、grant、运行目录与 HOME 辅助操作沿用相同路径，宿主新文件归当前用户所有。Agentbox 从 Docker 的 `SecurityOptions` 检测模式；rootless 端点须为当前用户拥有的 unix socket，不支持 SSH/TCP 或他人的 rootless daemon。宿主以 root 运行仍被拒绝。需重建含新 helper 的镜像；仅升级宿主 CLI 不足以完成部署。

rootless 中 CLI 用户名和 HOME 仍为宿主值；helper 在 euid 为 0 且未设置 `IS_SANDBOX` 时注入 `IS_SANDBOX=1`，供 Claude bypass 模式使用。这依赖 Claude 未文档化的开关，升级 Claude 后须复验。重复 UID 0 条目会令部分账户工具告警，拒绝 root 的工具需自行配置。通过 sudo/su 切换其他 UID 可能生成 subuid 属主文件，须在容器内清理。rootless 暂不支持 `network = "proxy"`。

Linux 宿主先安装并配置 NVIDIA 驱动与 NVIDIA Container Toolkit，rootless 还须完成 Toolkit 的 rootless 配置（如 `no-cgroups`）。Agentbox 不修改宿主配置。在 workspace grant（`agentbox grant edit .`）中，所有 TOML 表之前加入：

```toml
workspace = "/home/user/project"
gpu = true
```

已有失败的环境升级操作会保留 journal 并沿原操作重试；关闭 GPU 不会取消或绕过该日志。先通过 `agentbox status --details` 查看阶段并保留 journal，恢复原升级所需条件后重试，勿手工删除状态来跳过迁移。

运行 `agentbox grant apply .` 后新容器获得全部 NVIDIA GPU，与其他任务共享，不独占、不提供显存或算力配额。省略或 `false` 不请求 GPU。GPU 开关在创建时生效，编辑文件不会立即撤销旧容器权限；grant apply 失败时旧容器保留原有 GPU 请求，成功后旧容器被删除，不保留旧代。NVIDIA 设备不能经 `[[device]]` 单独授予。GPU 开关也不要求 CUDA 基础镜像；CUDA runtime 与框架由项目或派生镜像提供，编译用的 CUDA Toolkit 见下文宿主透传。

GPU 新容器默认使用 2 GiB 私有共享内存。grant 顶层可设置 `shm_size = "4g"`（须在所有表之前），与 GPU 开关无关；只接受正整数加小写 `m` / `g`，按二进制单位换算，至少 `64m`，Linux 上不能超过宿主 `/proc/meminfo` 的 `MemTotal`。非 Linux 只检查格式与下限。未设置且未启用 GPU 时沿用 Docker daemon 默认值。修改或删除该键后运行 `agentbox grant apply .`，换容器生效并保留可写层。

共享内存上限按实际使用消耗宿主 RAM，不预留内存，与 GPU 显存独立；2 GiB 不保证覆盖所有模型或并发规模。Agentbox 不支持宿主 IPC；grant 拒绝挂载 `/dev/shm`（与其他 `/dev` 路径相同）。旧容器不会自动迁移，stop/start 也不会改变容量。doctor 报告容量或 IPC 不符时，可显式设置 `shm_size` 后运行 `agentbox grant apply .`，或运行 `agentbox reset .` 放弃可写层。

`gpu = true` 时，新容器自动只读挂载宿主默认 CUDA Toolkit：`/usr/local/cuda` 解析后的真实目录（须含 `bin/nvcc`）同时挂到容器内相同路径和 `/usr/local/cuda`，设置 `CUDA_HOME=/usr/local/cuda`，并把 `/usr/local/cuda/bin` 追加到 PATH 末尾（登录 shell 经 `/etc/profile.d/agentbox.sh` 同样处理）。库搜索路径经镜像的 `/etc/ld.so.conf.d/zz-agentbox-cuda.conf` 在创建容器时运行一次 `ldconfig`，不设置 `LD_LIBRARY_PATH`，因此 torch wheel 经 RUNPATH 引用的 `nvidia/*` 库优先于 Toolkit 库，与宿主经 `LD_LIBRARY_PATH` 的顺序不同；需要相同顺序时自行设置。宿主有多个 Toolkit 时，可在 grant 顶层（所有表之前）用 `cuda = "/usr/local/cuda-13.2"` 指定真实目录（不能是软链接）；该键要求 `gpu = true`、仅 Linux，修改后运行 `agentbox grant apply .`。Agentbox 不检查 Toolkit 与驱动、torch 或项目依赖的版本兼容性，编译器使用镜像 gcc，不透传宿主 gcc；不支持发行版 `nvidia-cuda-toolkit` 包（文件散装在 `/usr/bin` 等目录），也不透传 cuDNN、NCCL 等系统目录中的开发文件。宿主没有 Toolkit 时不挂载，`gpu = true` 只提供设备与驱动库，不含编译环境。

挂载的 Toolkit 记录在容器 label `agentbox.cuda` 中，不进入 grant digest。宿主切换默认版本、新装或删除 Toolkit 后，`status` 与 `doctor` 提示 `agentbox grant apply`，保存可写层后换容器，按宿主当前默认重新挂载；此前创建的 GPU 容器没有该 label，宿主有 Toolkit 时同样提示；这类容器换容器后获得挂载与环境，但仍缺少镜像中的库搜索路径配置与登录 shell 脚本，处理方式见下文登录 shell 一段。宿主在同一目录内原地升级补丁版本时挂载立即反映新文件，不提示换容器，正在进行的编译可能读到新旧混杂的文件。label 记录的目录被删除后容器无法启动，managed 调用前报错；运行 `agentbox grant apply` 换容器；若换容器需要启动已停止的旧容器检查挂载遮蔽而启动失败，先恢复该目录，或用 `agentbox reset .` 放弃可写层。`status --details` 与 `doctor` 显示挂载的 Toolkit 路径与 `nvcc --version`、宿主当前默认及两者是否一致。

任务可用 `CUDA_VISIBLE_DEVICES=0` 自行选卡；它不缩小容器授权。Agentbox 不自动转发宿主同名变量。容器保持独立 PID namespace，不挂载宿主 `/proc` 或 Docker socket；NVML 仍可能返回外部 GPU 进程信息。不要把这些外部 PID 直接作为容器内信号目标。

GPU 容器每次启动记录宿主驱动版本，会话前发现变化时，空闲容器自动重启，有活动会话则要求先结束会话；也可手动 `agentbox stop` 后再开始任意会话或运行 `agentbox exec . -- true`。无记录或读不到宿主驱动版本时不自动重启。真实驱动升级后的恢复仍待宿主维护窗口验收。`status --details` 和 `doctor` 只读报告期望/实际 GPU 请求与驱动记录，不执行 `nvidia-smi` 或 CUDA 计算；若默认 runtime 为 NVIDIA 或镜像设置 `NVIDIA_VISIBLE_DEVICES`，关闭 grant 后仍可能暴露 GPU，doctor 会警告。

宿主工具通过统一工具层提供：Linux 优先硬链接当前宿主 CLI，跨文件系统或属主限制时本地复制；macOS 下载同版本 Linux 产物。ccstatusline 与平台无关，Linux 与 macOS 都复用宿主安装，只支持依赖已打包进 `dist/ccstatusline.js` 的版本（旧版本提示升级宿主 ccstatusline）。Linux 宿主与镜像架构必须一致。宿主没有的工具（Claude/Codex/Grok/ccstatusline/uv/uvx/gh）在容器内也没有，不下载，agent 需要时可在容器内自行安装；macOS 上宿主已有 uv/gh 时下载 release manifest 固定版本的 Linux 产物。请求的 CLI 不可用时 managed 调用立即报错并给出恢复方式；`uv = true` 要求宿主已安装 uv。下载只在 macOS 上进行，stderr 显示来源主机与进度，不设时限，可按 Ctrl-C 中断（不留下不完整版本），之后配置代理或 `[tools.mirrors]` 重试。每次 managed 调用刷新工具与 PATH，宿主升级或移除工具无需重建；新版本发布后每个工具只保留当前与上一个版本。宿主有某个工具但准备失败时沿用上次的版本并警告，不影响容器启动；doctor 逐个报告宿主来源、已发布版本与各容器最近一次刷新结果。`--version` 始终报告宿主版本。`XDG_DATA_HOME`、配置与状态路径应在不同启动方式之间保持稳定。

容器 `/etc/profile` 会为登录 shell（如 `bash -lc`）重设 PATH；镜像的 `/etc/profile.d/agentbox.sh` 随后把工具层目录 `/run/agentbox/tools/bin` 加回 PATH 开头，已存在时不重复。

该脚本与 GPU 使用的 `/etc/ld.so.conf.d/zz-agentbox-cuda.conf` 只存在于用新镜像创建的容器中。同一 epoch 内的 `agentbox upgrade` 在原容器中执行环境迁移，镜像新增的这两个文件也由迁移交付；`grant apply`（含重新挂载 Toolkit）保存的是旧容器的可写层，本身不会带来这两个文件。doctor 检查运行中的容器，缺失时警告并提示 `agentbox upgrade`。其他选择：

* `agentbox reset .`：以当前镜像新建容器，放弃旧可写层（容器内自行安装的软件丢失），经确认后执行，HOME、workspace 与 grant 保留；旧容器被删除。
* 跨 epoch 或 unversioned 镜像改变时，`agentbox upgrade` 同样以新镜像创建容器，旧可写层不合并，HOME 保留。
* 需要保留可写层时，自行以 root 把仓库 `image/rootfs/` 下的文件复制到容器内同一路径，例如 `docker cp image/rootfs/etc/profile.d/agentbox.sh <容器>:/etc/profile.d/agentbox.sh`；GPU 容器另复制 `zz-agentbox-cuda.conf` 并运行 `docker exec -u 0 <容器> ldconfig`。Agentbox 不管理这样复制的文件。

Codex 的 shell 快照保存在 HOME 的 `~/.codex/shell_snapshots/`，换容器或 reset 后仍保留：处理后请开启新会话；恢复的旧会话若仍找不到工具，删除该目录下的旧快照再开启新会话。Agentbox 不自动删除或改写快照。

容器内更新器目标由只读空挂载保护，请在宿主更新 CLI。交互式终端会话中，若 Codex/Grok 在容器 HOME 留下的更新检查缓存显示有更新版本，会在 stderr 提示更新宿主 CLI；不联网检查，Claude 不提示，非终端会话不提示。`agentbox doctor` 报告来源、复制退回、退回旧版本、glibc 兼容性与影子安装。

可用 `[tools.mirrors]` 设置 `github`、`claude`、`npm` 分发镜像。下载只使用这些显式镜像和标准代理环境变量，不读取宿主 npm registry 或 uv index，并校验官方或 release manifest 的完整性信息。uv 宿主共享缓存复用（FUSE 联合视图）尚未交付，详见对应计划。
