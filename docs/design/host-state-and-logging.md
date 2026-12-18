# Host 侧状态与日志

## 1. 目录布局

遵循 XDG 风格，macOS 使用同样路径。状态不写入 workspace。

```text
~/.config/agentbox/                      用户编辑
    config.toml                          全局配置；setup 生成模板，可选
    workspaces/<project>-<id12>.toml     workspace grant；manage 生成模板

~/.local/state/agentbox/
    workspaces.json                      managed workspace 登记（第 2 节）
    locks/
        workspaces.lock                  登记写入
        <workspace-id>.lock              provisioning：只包住 find/create/start
        <workspace-id>.maintain.lock     会话共享 / 维护独占（upgrade-and-migration.md）
        proxy.lock                       全局代理维护独占 / 启动及登记共享
        uvcache.lock                     uv 联合视图
    environments/<workspace-id>.json     环境状态：active 容器、已应用版本、helper 协议、维护 journal（upgrade-and-migration.md）
    release/manifest.json[.image]        缓存的环境 manifest 及其绑定的本地镜像，由 pull 与 upgrade 写入（upgrade-and-migration.md）
    tmp/<operation-token>/               替换时的 /tmp 归档与压平临时文件，0700，完成或恢复后删除（upgrade-and-migration.md）
    migrate/<id12>/                      跨 epoch 重放的 journal、报告与备份（upgrade-and-migration.md）
    empty/                               CLI 更新器目标上只读空挂载的源（tool-layer.md）
    tools/versions/                      宿主工具 --version 结果，按源身份缓存（tool-layer.md）
    linkagent/                           uv 硬链接代办的控制 socket、启动锁与存活锁，不挂进容器
    run/<id12>/<serial>/                 每个容器一个 run 目录，本身不挂载
        rw/                              读写挂到 /run/agentbox
            ro/                          ro/ 的挂载点
            exec/<exec-id>.{lock,pid,...}  会话锁与会话期投影文件，会话结束删除
            files/                       附属配置文件快照
            uv-link.sock                 uv 硬链接代办的每容器数据 socket
            tools、config、tools.json、container.json   指向 ro/ 的兼容软链接
        ro/                              只读挂到 /run/agentbox/ro
            container.json               派生的容器信息
            tools.json、tools/bin/       工具层选择结果与 PATH 软链接
            config/                      宿主生成的包管理器配置（Linux）
        reaper.lock、reaper.sock、tunnel.log、proxy-forward.json
        aux-protocol、gpu-driver、grants.json、proxy-route、resolv.conf
    run/<container>/                     旧布局：整个目录可写挂到 /run/agentbox
    proxy/                               代理配置快照、拓扑、keeper 与网关登记，仅宿主可见（network-proxy.md）
    logs/agentbox.jsonl[.N]              执行日志（第 4 节）

~/.local/share/agentbox/tools/           统一工具层，只读挂到 /opt/agentbox/tools（tool-layer.md）
~/.cache/agentbox/uv/                    Linux rootless 的 uv 共享缓存联合视图与 link-agent.log（tool-layer.md）
~/.local/lib/agentbox/bin/               shim 目录
~/.local/bin/agentbox                    主程序
```

* 所有状态文件以临时文件加 rename 原子写入。读取不加锁，写入各自加锁。
* 工具层与 uv 缓存的布局见[工具层](tool-layer.md#2-布局)第 2、10 节。
* run 目录的划分（`rw/` 与 `ro/`、宿主专用文件留在根目录、宿主经限定在 `rw/` 上的目录句柄访问容器可写部分）见[容器](container.md#3-运行目录-runagentbox)第 3 节。serial 记在环境状态与容器 label 中，容器改名不移动 run 目录。run 目录不是 tmpfs，随容器 stop/start 保留。
* `proxy/` 中的 pending 与 active 快照、`active.json`、拓扑记录、keeper 的锁、socket 与日志、网关登记 `gw/` 与撤销索引 `gw-index/` 都不挂进容器，网关不以容器可写文件作为鉴权依据（[网络代理](network-proxy.md#4-生命周期与锁)第 4、5 节）。
* reaper 以 `exec/<exec-id>.lock` 为入口，删除同 id 的 `<exec-id>.*`。投影文件与清单写在 lock 创建之前，shim 在此窗口被 SIGKILL 会残留；内容不是凭据，窗口很小。

## 2. Managed workspace 登记

`workspaces.json` 是单个 JSON 文件，带 `schemaVersion`，key 为 canonical path，值记录 profile 与登记时间。未来 schema 的文件拒绝读写。

`unmanage` 删除该 workspace 的全部资源：容器、它独有的快照镜像、grant 文件、环境状态、run 目录、锁文件与登记条目。HOME 默认保留，只在确认或 `--delete-home` 时删除；`--yes` 不包含 `--delete-home`。有活动会话或未完成的维护 journal 时拒绝；未完成的首次创建除外，它没有需要保护的旧容器。保留的 HOME 在 `list` 中显示为 `home only`，重新 `manage` 同一路径时复用。对外行为见 [使用](../user/usage.md#取消登记)。

## 3. 管理命令

命令清单、确认提示与 `--all` 的交互见 [使用](../user/usage.md#命令一览)，配置命令见 [配置](../user/configuration.md#全局配置)。以下是实现上的约束。

### 3.1 配置失效时的行为

`config.toml` 与 grant 的校验由 `config check`、`grant check`、`doctor` 与每次加载共用同一实现。配置无效时：

* 会改变容器或依赖配置的命令（`exec`、`grant apply`、`upgrade`、`reset`、`export`、`import`）以退出码 95 失败，提示按出错的文件给出 `agentbox config check` 或 `agentbox grant check` 之一；
* 只读或修复用的命令（`list`、`status`、`doctor`、`config`、`logs`、`stop`、`manage`、`unmanage`）报告错误但照常运行，保证用户能在配置损坏时排查与修复。

静态校验包括：不可读或 TOML 语法错误；未知键（报告键路径与行号）；值类型错误；四个 CLI 投影段的 `keys` 含保留键（见 [agent 配置](agent-config.md#1-边界)第 1 节）；`[session] env` 有空条目、无名的 `!`、非法通配或追加保留变量，其他列表禁止通配，宿主命令列表禁止未知 CLI；`[[session.files]]` 的 `host` 非绝对且非 `~` 开头、`guest` 非相对路径或以 `..` 逃逸、同一 `guest` 重复；`[image] tag` 为空。"必需附属文件在宿主上存在"依赖宿主状态，不属于静态校验：`config check` 顺带报告，会话在投递时判定。代理配置的校验与应用见[网络代理](network-proxy.md#1-定位与平台)。

配置文件只通过编辑器与 `config edit` / `grant edit` 修改，不提供 `set`/`get`：改写 TOML 会丢失模板中的注释。模板已存在时 `setup` 不覆盖，重装是正常操作。

### 3.2 status、list 与 doctor

三者都基于统一评估（[升级与迁移](upgrade-and-migration.md#4-统一评估)第 4 节），只读：不启动容器、不拉取镜像、不写状态。每个待处理项只指向一个命令。`list` 每个 workspace 一行，NOTE 汇总镜像、grant 与 HOME 的待处理项；改 `permission` 不会成为待处理项。

`doctor` 输出按节分组，节内为 `[ok]` / `[warn]` / `[fail]` / `[info]` 行，末尾给出计数（`[info]` 不计数）。级别按影响划分：

* `fail`：阻断正常使用（无法启动 managed 会话，或某项功能不可用），且不会自行恢复；只有 `fail` 使退出码非零；
* `warn`：功能降级或需要用户处理，但不阻断；
* `info`：下一次 managed 会话或 `exec` 会自动修复的暂时状态、可选项，或纯说明。

doctor 不为确认状态而等待、重试或启停任何进程。检查范围：

* 全局：`config check` 的全部项目、Docker 可用、镜像存在且 helper 协议与 CLI 一致（读 label，不启动容器）、shim 目录在 PATH 中且靠前（PATH 中是未展开的字面 `~/…` shim 目录时单独报 fail 并给出改法：多数程序查找 PATH 时不展开 `~`）、宿主 CLI 可解析且不是自身；
* 各 CLI 的凭据来源与宿主配置：Claude 凭据变量是否存在、Claude settings 与 `statusLine` 可解析并列出被丢弃的键；Codex 凭据来源（`host` 来源为 warning，见 [agent 配置](agent-config.md#71-凭据来源)第 7.1 节）；Grok 凭据变量与宿主 config；Agy 安装、工具层、认证来源与凭证条目是否存在（只做存在性探测，不读取值，不触发钥匙串弹框）；
* 会话输入：`[[session.files]]` 的必需文件存在且可读，因指向 loopback 而不会转发的代理变量（只列变量名）；
* 每个已登记 workspace：与 status 相同的评估、grant 检查（见 [grant](grants.md#7-doctor-检查)第 7 节）、工具层来源与影子安装、包管理器配置来源、HOME 卷标签与布局、`stale-hostname`、孤立 HOME；
* `docker volume prune --all` 可能删除整卷 HOME 的风险（只在 doctor 与 unmanage 确认中提示）。

检查不得输出 key、OAuth 凭证值、`auth.json` 原文、endpoint、对话内容或任何环境变量值。

GPU、共享内存与 CUDA Toolkit 的诊断见 [GPU](gpu.md#6-诊断)第 6 节，工具层与 uv 缓存的诊断见[工具层](tool-layer.md#7-诊断)第 7、10 节；daemon 模式无法判定时容器用户项的处理见[运行用户](container-user.md#2-daemon-模式检测)第 2 节，rootless 下代理项见[运行用户](container-user.md#6-rootless-限制)第 6 节。

## 4. 执行日志

日志是正式功能。每次 invocation 追加一行 JSON 到 `logs/agentbox.jsonl`；单行小于 4 KB，以保证多进程并发 append 的原子性，超长时依次丢弃 `argShape`、丢弃 `error` 与名字列表、截短路径等字段，仍超长则不写。按大小（4 MiB）轮转，保留 3 份。字段定义见 `internal/logging`，约束如下：

* `execId` 出现在所有事件中，包括 `reject` 与 `passthrough`，使终端输出的 id 可在日志中查到；
* host passthrough 因进程替换只写开始记录，没有耗时与退出码；
* `reason` 记录 routing 命中的规则（见 [shim 与 routing](shim-and-routing.md#6-routing-判定)第 6 节）；`errorCategory` 取 `agentbox`、`config`、`docker`、`provisioning`、`cli` 之一，`config` 对应退出码 95；
* 只记名字或来源、不记值的字段：网关替换的变量（`gatewayEnv`，见[网络代理](network-proxy.md#5-凭据网关)第 5 节）、loopback 代理转发的变量与容器端口（`proxyForward`）、未转发的代理变量（`droppedEnv`）、Codex 与 Agy 生效的凭据来源、因调用者自带 `--settings` 而未应用的投影键（`configSkipped`）、未投递的 optional 附属文件（`optionalMissing`）；
* `permission` 与 `permissionSource` 记录本次写入的审批默认及其来自默认值还是 workspace 文件，二者不是秘密；
* `notices` 为提示列表（`code` 与 `message`，见[会话执行](session-execution.md#6-进度与提示notices)第 6 节），只含名字与路径；
* `error` 为脱敏后的失败原因。宿主配置文件（Agentbox 配置、grant、各 CLI 的 settings/config）的解析错误只记路径与行列位置，不记解析库给出的原文片段。

`agentbox logs` 读取包括轮转出的旧文件。修复建议由 `errorCategory`、错误类型与提示 code 查表得出，不做自由推断，例如配置错误指向对应文件的 check 命令，`stale-grant` 指向 `grant apply`，helper 协议问题指向 `upgrade`，docker 与 provisioning 错误指向 `doctor`。passthrough 记录显示 `reason` 与 cwd，用来回答"为什么这次没进容器"；完全没有记录说明 shim 未被调用，由 doctor 检查 PATH。输出遵循第 5 节，不展示日志未记录的内容。

## 5. 隐私

日志绝不记录：prompt、模型输出、stdout、stderr、源码、API key、OAuth 凭证值（access token、refresh token 及完整载荷）、任意环境变量的值、完整 argv 值。OAuth 凭证值也不出现在错误信息、提示或 doctor 输出中。

`claude -p "<prompt>"` 的 prompt 直接出现在 argv 中，因此 argv 只以 `argShape` 记录，采用白名单：flag 名保留，只有白名单 flag（如 `--output-format`、`--input-format`、`--model`）的值保留，其他 flag 的值记为 `<redacted>`，位置参数记为 `<arg>`。非白名单 flag 不消费下一个参数，因此紧随其后的秘密仍按位置参数遮蔽。
