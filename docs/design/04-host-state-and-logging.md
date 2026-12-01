# Host 侧状态与日志

## 1. 目录布局

遵循 XDG 风格,macOS 也使用同样路径。

```text
~/.config/agentbox/
    config.toml                 镜像 tag/digest、白名单、日志开关;安装时由 `setup` 生成模板,可选
    workspaces/<project>-<short-hash>.toml   workspace grant 与审批默认 permission(02 §§8.6,15),manage 时生成模板,用户编辑
    profiles/                   预留

~/.local/state/agentbox/
    workspaces.json             managed workspace 列表
    locks/proxy.lock                     全局代理维护独占 / 启动及登记共享
    locks/<workspace-id>.lock            provisioning 锁
    locks/<workspace-id>.maintain.lock   会话共享 / 维护独占
    environments/<workspace-id>.json     当前容器、已应用 revision 与 helper 协议，schema 3
    release/manifest.json                缓存的 GHCR 环境 manifest
    empty/                               CLI 更新器目标上只读空挂载的源
    tools/versions/                      宿主工具 --version 结果,按源身份缓存
    tmp/<operation-token>/               保存可写层时的 /tmp 归档(tmp.tar,0600)与压平临时文件;目录 0700,替换完成或回退后删除
    run/<container>/            run 目录本身不挂载(02 §6);旧布局容器(无 agentbox.run-layout label)整体挂到 /run/agentbox,rw/ 与 ro/ 的内容直接位于此处
        gpu-driver                            GPU 容器最近一次启动的宿主驱动版本首行;读取失败删除
        grants.json                           create 时的 grant(含 GPU 开关)与挂载源 (dev, inode),供 doctor 比对(02 §15.4)
        reaper.lock
        reaper.sock                           reaper 控制 socket(loopback 代理转发),仅新布局创建
        proxy-forward.json                    loopback 代理转发登记
        tunnel.log                            reaper 隧道 stderr
        aux-protocol                          容器 helper 协议缓存
        proxy-route、resolv.conf              代理网络 grant 的路由记录与只读挂到 /etc/resolv.conf 的单文件
        ro/                                   只读挂到容器 /run/agentbox/ro
            container.json
            tools.json                        本次刷新选中的工具版本与来源,供 doctor 与 uv 启动器读取
            tools/bin/<cmd>                   容器 PATH 软链接 -> /opt/agentbox/tools/<tool>/current/bin/<cmd>
            config/{uv.toml,pip.conf,condarc} 宿主生成的包管理器配置(Linux)
        rw/                                   读写挂到容器 /run/agentbox
            ro/                               ro/ 的挂载点
            tools、config、tools.json、container.json   指向 ro/ 的兼容软链接(02 §6)
            uv-link.sock                      uv 硬链接代办的每容器数据 socket
            exec/<exec-id>.lock
            exec/<exec-id>.pid
            exec/<exec-id>.claude-settings.json   Claude settings 投影(02 §8.3),会话结束删除
            exec/<exec-id>.grok-config.toml       Grok config 投影(02 §8.5),会话结束删除
            exec/<exec-id>.agy-settings.json      Agy settings 投影(02 §8.7),会话结束删除
            exec/<exec-id>.agy-oauth-token        Agy 会话期 OAuth 凭证(02 §8.7),会话结束删除
            exec/<exec-id>.files.json             附属配置文件清单(02 §8.4)
            files/                                附属配置文件快照
    proxy/                     仅宿主可见,不挂进 workspace
        topology.json          固定 network ID 与 subnet
        pending/<digest>/      config.yaml/bootstrap.sh/snapshot.json
        active/<digest>/       生效配置快照
        active.json            applying/ready/failed 指针
        gw/                    token 哈希 -> 凭据登记(0600)
        gw-index/<container>/  撤销索引与宿主 session flock(0600)
        keeper.lock            singleton flock
        keeper.sock            控制与健康接口(0600)
        keeper.log[.1]         4 MiB 轮转
    logs/
        agentbox.jsonl

~/.local/share/agentbox/tools/   统一工具层,只读挂载到容器 /opt/agentbox/tools
    <tool>/<version>-<identity>/  版本目录,入口为 bin/<cmd>
    <tool>/current                -> 当前版本;只保留当前与上一个版本

~/.cache/agentbox/uv/          $XDG_CACHE_HOME/agentbox/uv，Linux rootless 的用户私有缓存
    <lower-id>/upper/          所有已授权 workspace 共用的写入层，无容量上限
    <lower-id>/work/           fuse-overlayfs 工作目录
    mnt/merged/               固定挂载点；父目录始终保留，readonly + rslave 挂到容器
    active.json               当前 lower 规范路径及路径/dev/inode 哈希
    fuse-overlayfs.log        宿主后台挂载日志；每次 managed 调用检测并按需恢复

~/.local/lib/agentbox/bin/      私有 shim 目录
~/.local/bin/agentbox           主 executable
```

uv 联合视图锁位于 `locks/uvcache.lock`。lower 变化成功切换后删除旧 upper；挂载前恢复 whiteout 与 opaque 标记；缓存回收使用容器内 `uv cache prune`。卸载时可运行 `fusermount3 -u "${XDG_CACHE_HOME:-$HOME/.cache}/agentbox/uv/mnt/merged"`。

硬链接代办的控制 socket、启动锁与存活锁位于 `$XDG_STATE_HOME/agentbox/linkagent/`，不挂进容器；每容器数据 socket 为 `run/<container>/rw/uv-link.sock`(旧布局为 `run/<container>/uv-link.sock`),容器内均为 `/run/agentbox/uv-link.sock`。日志为 `<C>/link-agent.log`（4 MiB 轮换，保留 `.1`），记录容器名、拒绝目标、类别和 errno；doctor 显示该容器最近最多五条记录，检查代办登记、socket、容器 listener 及 lower/upper/目标的文件系统。诊断不启动或修复代办。managed 调用按需启动代办并登记，RunDir 丢失会自动注销；版本或构建变化会替换旧代办。upper 按块统计包含与 venv 共享的块。

不把状态散落到 workspace。reaper 以 `<exec-id>.lock` 为入口,并删除同 id 的 `<exec-id>.*`(含 settings 投影与清单)。这两类文件写在 lock 创建之前,若 shim 在此窗口被 SIGKILL 会残留;内容不是凭据,窗口很小。

## 2. Managed workspace 状态

`workspaces.json` 单文件,key 为 canonical path:

```json
{
  "schemaVersion": 1,
  "workspaces": {
    "/Users/alice/src/demo-app": { "profile": "default", "managedAt": "2026-09-21T16:00:00+08:00" }
  }
}
```

* 写入时用临时文件加 rename 保证原子;
* 读取不需要锁;写入用 `locks/workspaces.lock`;
* `agentbox unmanage PATH` 删除该 workspace 的全部资源:全部容器、它独有的快照镜像、grant 文件、environment state、run 目录、锁文件与本条目;HOME 只在交互确认(`Also delete HOME? [y/N]`)或带 `--delete-home` 时删除。没有 tty 又没带 `--yes` 时退出 2 并列出动作,`--yes` 不包含 `--delete-home`;有活动会话时列出会话后拒绝,有未完成的维护 journal 时拒绝并给出恢复命令。路径被移动或删除后用 `--id`(唯一前缀)删除;保留的 HOME 在 `agentbox list` 中显示为 `home only`,重新 `manage` 同一路径时自动复用。

## 3. 管理 CLI

```bash
agentbox manage [PATH]
agentbox unmanage [PATH|--id ID] [--yes] [--delete-home]
agentbox list
agentbox status [PATH] [--details]
agentbox exec [PATH] -- <command>
agentbox stop [PATH]
agentbox export [PATH|--id ID|--all]
agentbox import [--replace] [--yes]
agentbox grant apply [PATH|--all] [--yes]
agentbox upgrade [PATH|--all] [--yes]
agentbox reset [PATH] [--yes]
agentbox config path|show|edit|check|apply
agentbox grant path|show|edit|check|apply [PATH|--all]
agentbox proxy status|stop [--force]
agentbox logs [--last|-f|--proxy [-f]|ID]
agentbox setup | uninstall | doctor | version | help
```

`list` 每个 workspace 一行:`WORKSPACE  ID  STATE  ENV  HOME  NOTE`。ID 为 12 位;STATE 为 `not created`、`stopped`、`running` 或 `home only`(unmanage 时保留的 HOME);HOME 为大小;NOTE 写待处理事项。workspace ID 一律显示 12 位,`--id` 接受唯一前缀;不显示 profile。交互确认统一为英文 `[y/N]`、默认 N;没有 tty 又没带 `--yes` 时退出 2 并在 stderr 列出动作;`--all` 先汇总再统一确认一次。

配置无效时(第 3.2 节),`exec`、`grant apply`、`upgrade`、`reset`、`export`、`import` 以退出码 95 失败;`list`、`status`、`status --details`、`doctor`、`config`、`logs`、`stop`、`manage`、`unmanage` 报告错误但照常运行,保证用户能在配置损坏时排查与修复。

`doctor` 至少检查:`config check` 的全部项目(proxy 的运行时检查见 Proxy 节)、每个已登记 workspace 的 `grant check` 项目、docker 可用、镜像存在、各容器工具层来源/退回警告/glibc 要求/影子安装(影子安装为 fail,不阻止会话)与包管理器配置来源、shim 目录在 PATH 中且靠前、宿主 CLI 可解析且不是自身、Claude 所需凭据环境变量是否存在(`ANTHROPIC_AUTH_TOKEN` 或 `ANTHROPIC_API_KEY`)、当前环境下的 Codex 凭据来源(`02` 第 8.1 节:报告 `env` 或 `host`;`host` 为 warning,因为 managed 会话会共用宿主 Codex 登录;只设置 `AGENTBOX_CODEX_BASE_URL` / `AGENTBOX_CODEX_API_KEY` 其中之一时 fail 并指出缺失的变量名;`host` 来源下检查所选 provider 可解析出合法 endpoint、`auth.json` 为可安全读取且受支持的 API-key schema;`env` 来源下不因 `auth.json` 缺失或不受支持而 fail)、Grok 所需凭据环境变量是否存在(`02` 第 8.5 节:当前 shell 无 `XAI_API_KEY` 时 warning,Claude-only 机器不因此 fail;设置了 `GROK_CONFIG` / `GROK_CONFIG_PATH` 时 warning,只列变量名;宿主 `~/.grok/config.toml` 可解析并列出投影键名,不含值;宿主 status line 配置可解析)、Agy 段落(`02` 第 8.7 节:宿主安装与版本、工具层可用性、认证来源 `api-key` 或 `oauth` 与宿主凭证条目是否存在——只做存在性探测、不读取值也不触发钥匙串弹框、宿主 `~/.gemini/antigravity-cli/settings.json` 可解析性与投影键名、审批设置键 `toolPermission` 是否受支持)、是否存在因指向 loopback 而不会转发的代理变量(`03` 第 2.2 节,warning,只列变量名)、宿主 Claude settings 可解析且列出被丢弃的键(只列键名)、宿主 `statusLine` 配置可解析、`[[session.files]]` 的必需宿主文件存在且可读、镜像 label 中 helper 协议与 CLI 要求一致（不启动容器探测）、workspace grant 各项(`02` 第 15.6 节,含生效审批默认 `full` / `ask`)、HOME 卷标签与 layout、旧容器 `legacy-shared-home`、active 容器 hostname 与推导值不一致(`stale-hostname`,warning,随下一次必要的换容器应用)、HOME 孤立目录(`list` 中的 `home only`)，以及 `docker volume prune --all` 风险(该警告只出现在 doctor 与 unmanage 确认中)。输出按节分组,节内为 `[ok]` / `[warn]` / `[fail]` 行,末尾给出计数摘要。检查不得输出 key、OAuth 凭证值、`auth.json` 原文、endpoint、对话内容或任何环境变量值。

第一阶段只实现实际需要的子集。未来可增加 `profile`。grant 文件(`02` 第 15 节)用与 config 相同的动词 `grant path|show|edit|check|apply` 维护(第 3.2.1 节);`status --details` 显示 grant 文件路径与生效摘要、文件中的 `permission` 与生效审批默认(`02` 第 8.6 节),以及 HOME 卷名、子路径与布局;`list` 的 NOTE 与 status 的待处理原因包含 image、grant 与 HOME(`stale-grant` / `grant-error` / `legacy-shared-home` / `home-error`)。改 `permission` 不会变成 `stale-grant`。旧的 `agentbox-home-<profile>` 数据不迁移;旧容器换新后旧历史不会出现在新容器,旧卷由 `uninstall` 单独确认后删除,或按计划文档第 5 节显式清理。`export [PATH|--id ID]` 输出单个 workspace 的 tar(HOME、grant 与原路径和 ID),要求容器已停止;`export --all` 输出整个 HOME 卷及全部 grant。`import` 只导入到原路径,归档路径与本机规范化路径不符时拒绝;目标未登记时一并登记;已有 HOME 时拒绝,`--replace` 经 y/N 确认后整份替换,要求容器已停止且没有活动会话,不合并;多条目归档(来自 `export --all`)遇到 ID 冲突时拒绝。孤立 HOME 用 `unmanage --id ID` 删除。

### 3.1 manage

`manage` 只登记 workspace 并生成 grant 模板,不创建容器;模板内容、已存在文件的警告与摘要见 `02` 第 15.1 节。容器在首次 claude/codex/grok/agy 或 `agentbox exec` 调用时创建;在终端中 `manage` 会询问 `Create the container now? [y/N]`(默认 N,非交互时不询问)。首次创建时自动拉取缺失的 base 镜像,进度写到 stderr(`agentbox: creating container ...`、`agentbox: pulling ... (not present locally)`、`agentbox: applying grant ...`、`agentbox: container ready (Ns)`);启动已停止的容器时只输出 `agentbox: starting container NAME`。

### 3.2 config

| 命令 | 作用 |
|---|---|
| `config path` | 打印配置文件路径 |
| `config show` | 打印合并默认值后的生效配置,每项标注来源 `default` 或 `file`(没有读取环境变量的设置项;文件位置随 `XDG_CONFIG_HOME`,在首行注明);`[proxy]` 标注 `applied: yes/no`,无法比较时为 `unknown` |
| `config edit` | 文件不存在时先写模板(与 `setup` 相同,已存在时不覆盖),再打开 `$EDITOR`(未设置时依次 `$VISUAL`、`vi`);退出后自动 `config check`,失败时退出 95 且不询问应用;`[proxy]` 有变化时询问 `Apply now? [y/N]`;`[image]` 有变化时提示 `agentbox upgrade --all`。无终端时退出 2,提示用 `config path` |
| `config check` | 只校验全局配置:静态校验、`[proxy]` 渲染与必需的辅助文件,有 `[proxy]` 时再运行 `mihomo -t` 与 upstream 探测(平台不支持代理时跳过并警告),列出全部错误,配置错误退出 95,代理运行时错误退出 92。不检查 grant,汇总检查由 `doctor` 负责 |
| `config apply` | 让 `[proxy]` 生效:渲染配置并重启 sidecar;没有 `[proxy]` 时无操作。其他设置在下次调用时生效 |

模板由 `agentbox setup` 生成;文件已存在时不覆盖,打印路径与修改时间,退出码 0(重装是正常操作)。`make install` 与 `install.sh` 均经由 setup。`grant` 使用同一组动词,作用于单个 workspace(或 `--all`),grant 模板由 `manage` 生成。不提供 `set`、`get`:`set` 需要改写 TOML,会丢失模板中的注释。

模板内容:

* 列表只列出追加和 `!` 拒绝的示例。环境变量、CLI 投影键和宿主命令从内置默认值开始，合并全局和 workspace 两层，任一层拒绝优先。附属文件通过全局 `[[session.files]]` 追加。
* 说明本文件除 `[image]`、`[proxy]` 外每次调用生效、无需 recreate;`[image]` 变更后 `list` 显示 `stale`,`[proxy]` 由 `config apply` 生效;
* 附属文件条目说明 `optional` 字段(`02` 第 8.4 节)。

校验规则(`config check`、`doctor` 与每次加载共用同一实现):

* 文件存在但不可读或 TOML 语法错误;
* 未知键(`MetaData.Undecoded()` 非空),报告键路径与行号;
* 值类型错误;
* `[session.claude_settings] keys`、`[session.codex_config] keys`、`[session.grok_config] keys`、`[session.agy_settings] keys` 含保留键(`02` 第 8.1、8.3、8.5、8.7 节;Grok 含精确键 `ui.permission_mode`);
* `[session] env` 有空条目、无名的 `!`、非法通配或追加保留变量。其他列表禁止通配，宿主命令列表禁止未知 CLI。旧 `[session.env_passthrough]` 报未知键并给出迁移提示。
* `[[session.files]]`:`host` 非绝对且非 `~` 开头、`guest` 非相对路径或含 `..` 逃逸、同一 `guest` 重复;
* `[image] tag` 为空。

"必需附属文件在宿主上存在"依赖宿主状态,不属于静态校验;`config check` 顺带报告,会话在投递时再判定。

代理的校验与应用由 `config check`、`config apply` 负责,管理命令只剩 `proxy status/stop [--force]`,日志为 `logs --proxy [-f]`,详见 [06 第 6 节](06-network-proxy.md#6-命令与验证)。

### 3.2.1 grant

| 命令 | 作用 |
|---|---|
| `grant path [PATH]` | 打印该 workspace 的 grant 文件路径 |
| `grant show [PATH]` | 文件内容;各项与宿主派生资源(用户 uid、设备 gid、CUDA Toolkit、uv Python 目录、conda prefix)及其是否已在容器中生效 |
| `grant edit [PATH]` | 文件不存在时先写模板,再打开编辑器;退出后自动 `grant check`,失败时退出 95 且不询问应用;容器未创建时提示 `will apply when the container is created`;已创建且需要换容器时询问 `Apply now? This creates a new container and keeps its writable layer. [y/N]`。无终端时退出 2 |
| `grant check [PATH\|--all]` | 校验 grant 语法、路径、平台支持,以及 `network = "proxy"` 所需的 `[proxy]` 配置;docker 不可用时平台检查降为警告;错误退出 95 |
| `grant apply [PATH\|--all] [--yes]` | 让 grant 与宿主派生资源的变化生效:只涉及会话级项时不动容器,否则保存可写层并换容器;新挂载会遮蔽已有内容时先列出并确认。`--all` 汇总后统一确认一次 |

配置错误导致退出 95 时,提示按出错的文件给出 `agentbox grant check` 或 `agentbox config check` 之一。

### 3.3 logs

```text
agentbox logs                    最近 N 次调用:时间 / CLI / 模式 / workspace / 退出码 / 错误与提示标记
agentbox logs <exec-id>|--last   单条详情:routing 原因、错误全文、提示、修复建议
agentbox logs --errors           只列失败或带提示的记录
agentbox logs --workspace PATH   按 workspace 过滤
agentbox logs -f                 持续跟随,用于在终端观察 AionUI 发起的调用
agentbox logs --json             原样输出 JSONL
agentbox logs --proxy [-f]       proxy sidecar 与 keeper 日志,不与上述选项组合
```

* 读取包括轮转出的旧文件;
* 修复建议由 `errorCategory`、错误类型与提示 code 映射得出,不做自由推断。例如:配置错误 → 指出文件与 `agentbox config check`;grant 错误 → 指出 grant 文件与 `agentbox grant check`;`agy` OAuth 凭据/配置错误 → 提示宿主登录、`GEMINI_API_KEY` 或 `agentbox doctor`;docker/provisioning → `agentbox doctor`;`stale-grant` → `agentbox grant apply`;`aux-protocol` → `agentbox upgrade`;
* passthrough 记录显示 `reason` 与 cwd,回答"为什么这次没进容器"(例如 AionUI 的 cwd 不在 managed root 内)。完全没有记录说明 shim 未被调用,由 `doctor` 检查 PATH;
* 输出遵循第 5 节隐私规则,不展示日志未记录的内容。

## 4. 执行日志

日志是正式功能。每次 invocation 追加一行 JSON 到 `logs/agentbox.jsonl`,单行小于 4 KB 以保证多进程并发 append 的原子性;按大小轮转,保留有限份数。

字段:

```json
{
  "time": "2026-09-21T16:00:00+08:00",
  "event": "session",
  "cli": "claude",
  "mode": "managed",
  "reason": "workspace-match",
  "cwd": "/Users/alice/src/demo-app/packages/web",
  "workspace": "/Users/alice/src/demo-app",
  "workspaceId": "a84d21c7...",
  "container": "demo-app-managed-a84d21c7e2f1",
  "profile": "default",
  "containerCreated": false,
  "execId": "...",
  "argShape": ["--print", "--input-format", "stream-json", "--output-format", "stream-json"],
  "argc": 9,
  "permission": "full",
  "permissionSource": "default",
  "childPid": 12345,
  "durationMs": 184000,
  "exitCode": 0,
  "errorCategory": null
}
```

* host passthrough 因进程替换只写 `event: "passthrough"` 的 start 记录,无 duration/exitCode;
* `reason` 记录 routing 命中的规则(`managed-env-guard`、`mode-override`、`host-command`、`version-probe`、`workspace-match`、`no-match`);
* `errorCategory` 取 `agentbox` / `config` / `docker` / `provisioning` / `cli` 之一;`config` 对应退出码 95(`03` 第 3 节);
* `gatewayEnv`(可选)只列出网关替换的凭据/endpoint 名字,不记真实值、token 或 URL;详见 [06](06-network-proxy.md);
* `proxyForward`（可选，managed session）每项含 `name`（变量名）与 `port`（容器端口），不记录变量值或目标 URL；
* `droppedEnv`(可选,managed session)列出因旧 helper 不支持 loopback 转发或 workspace 已走 TUN 而未转发的代理变量名(`03` 第 2.2 节),只记名字,不记值;为空时省略;
* `codexCredentialSource`(managed Codex session)记录本次生效的 Codex 凭据来源 `env` 或 `host`(`02` 第 8.1 节),只记来源名,不记 endpoint 或 key;凭据来源解析失败而拒绝的会话(`event: "reject"`)不写该字段;
* `agyCredentialSource`(managed Agy session)记录本次生效的 Agy 凭据来源 `api-key`、`oauth-keychain`、`oauth-secret-service` 或 `oauth-file`(`02` 第 8.7 节),只记来源名,不含 token 或载荷;凭据解析失败而拒绝的会话不写该字段;
* `configSkipped`(可选)列出因调用者自带 `--settings` 而未应用的 Claude 或 Agy 投影键名,不含值;为空时省略。此时 8.6 节的审批默认(及 Agy `api-key` 模式的 `modelProvider`)也不写入。Grok 不让位,被丢弃的 overlay 变量只以提示记录;
* `permission`(managed session)为本次写入的审批默认 `full` 或 `ask`;`permissionSource` 为 `default`(文件省略或缺失)或 `workspace`(文件显式给出)。二者都不是秘密,可以直接记;为空时省略;
* `execId` 在所有事件中都存在,包括 `reject` 与 `passthrough`,使终端输出的 id 可在日志中查到;
* `error`(可选)为失败原因的脱敏文本,截断至整行不超过 4 KB;为空时省略。宿主文件(Agentbox `config.toml`、grant、Claude settings、Codex config、Grok config、Agy settings)的解析错误只记路径与行列位置,不记解析库给出的原文片段;
* `notices`(可选)为提示列表,每项 `{"code": "...", "message": "..."}`(`03` 第 6 节,含 `agy-settings-skipped`、`agy-arg-unsupported` 等),只含名字与路径,不含值;为空时省略。取代原 `configWarnings` 字段:保留键已改为配置错误,其余原 `configWarnings` 条目改记为提示;
* `optionalMissing`(可选)列出按设计未投递的 `optional` 附属文件条目的 `guest` 路径,便于排查"为什么某个配置没进容器";为空时省略。

## 5. 隐私

默认绝不记录:prompt、模型输出、stdout、stderr、源码、API key、OAuth 凭证值(access token、refresh token 及完整载荷)、任意环境变量、完整 argv 值。OAuth 凭证值绝不出现在日志、错误信息、提示或 `doctor` 输出中。

`claude -p "<prompt>"` 的 prompt 直接出现在 argv 中,因此 argv 记录采用 **白名单制**:只有白名单中 flag 的值被保留(如 `--output-format`、`--input-format`、`--model`),其他 flag 的值一律记为 `<redacted>`,位置参数记为 `<arg>`。可选记录 argv 的 sha256。

可提供显式 debug/sensitive logging mode,默认关闭。

### 3.3 统一维护

`status` 与 `doctor` 复用 `container.Assessment`，只读比较本地实际状态与配置目标；不启动容器、拉取镜像或写入迁移状态。阻止使用的问题退出非零，只有可升级项或可回收资源时仍为 0。grant 无效时，下一步只指向修正 grant 与 `agentbox config check`，不提示 upgrade/reset；已停止容器的 bind 源缺失时按阻止报告，文案与启动前的预检相同。每个检测项只指向一个命令:grant 或宿主派生资源与容器不符指向 `agentbox grant apply`,新环境 revision、epoch、helper 协议或镜像新增文件缺失指向 `agentbox upgrade`,容器被外部删除指向 `agentbox reset`,未完成的维护 journal 指向原命令。details 展开容器、挂载、HOME、helper 协议和 CLI/镜像源 commit。

环境状态 schema 从 1 升到 2，新增已应用 helper 协议、每代协议，以及操作固定目标镜像 ID。`upgrade` 在维护锁下先把 schema 1 原文备份到 `.schema1.backup`，再原子写入当前 schema；这个迁移不依赖镜像。schema 3 只在 operation 中新增可选的 `snapshotToken`，schema 2 文件直接读取、不需迁移，下一次保存时写为 schema 3；此后旧 CLI 按“状态 schema 新于 CLI”拒绝写入。fresh install 之前的格式与旧共享 HOME 不迁移；状态 schema 或 helper 协议新于 CLI 时拒绝写入和会话，不提供降级迁移。revision 不参与 helper 兼容判定。

`upgrade` 自动拉取所需镜像，固定本地镜像 ID 与发布 manifest。同一 epoch 的组件和 helper 迁移在原容器内完成，保留容器 ID，镜像新增文件也由迁移交付；grant 或宿主派生资源（CUDA 路径、uv Python 目录、conda prefix、设备 gid、用户 uid）引起的创建参数变化由 `grant apply` 保存可写层后换容器。跨 epoch 与 unversioned 切换到发布环境时，`upgrade` 用新镜像创建容器，不合并旧可写层，执行前列出影响并询问 `Continue? [y/N]`；新挂载遮蔽已有文件时列出路径并询问 `Continue? [y/N]`（尽力而为，无法检查的路径列为 `not checked`），迁移会覆盖用户安装的较新组件时列出组件并询问 `Replace? [y/N]`；非交互时须 `--yes`，否则退出 2。hostname 不单独触发换容器。

`reset` 用当前镜像和当前 grant 新建容器，丢弃可写层，经 y/N 确认（容器已不存在时不确认）；HOME、workspace 与 grant 保留。`grant apply`、`upgrade`、`reset` 成功后都删除旧容器和不再被引用的旧快照，不保留旧代，不提供 rollback 或 prune；失败时保留旧容器和 journal，重跑同一命令续做，旧容器在新容器就绪前保持原有运行状态。快照打 tag `agentbox-snapshot:<id12>`。任一 workspace 的状态文件无法读取时，无法判定的快照保留，status/doctor 报告数量和原因。snapshot 维护在 `docker commit` 之前生成 token 写入 operation 并保存，提交时附加 label `io.agentbox.operation=<token>`；commit 中崩溃后续做时，若 operation 尚无快照 ID，只接管 workspace 与 token 都匹配的镜像并跳过再次 commit。

保存可写层的替换（`grant apply` 换容器、迁移旧布局的 `upgrade`）不把 `/tmp` 放进快照。规划阶段统计 `/tmp`（容器内 `du -x`，已停止的容器为此临时启动再停止）、其余可写层改动（`SizeRw` 减 `/tmp`）、已有快照层与所需宿主临时空间，空间不足时在确认前退出，否则询问 `Continue? [y/N]`；`--all` 汇总后统一确认，执行时重新统计并再次检查空间，数字变化不重复询问。执行时：

1. 已停止的旧容器临时启动；目标镜像中的 `agentbox-exec` 经 run 目录 `rw/` 交付给旧容器，不写入可写层，也不依赖镜像中的 `tar`；
2. helper 以容器 root 把 `/tmp` 打成不压缩的 tar，经 `docker exec` stdout 写到宿主 `tmp/<operation-token>/tmp.tar`，fsync 后在 operation 中记录大小、sha256、条目数与字节数；socket 与挂载点（含 grant 挂入 `/tmp` 的内容）跳过；
3. 清空旧容器的 `/tmp`（跳过挂载点），再正常 commit、save、压平、load；压平丢弃 `/tmp` 的子条目，只保留删除基础镜像条目的 whiteout；
4. 新容器启动后、接受前，helper 从 stdin 读取 tar 解到 `/tmp`，不覆盖已有条目，校验条目数与字节数后记录 `tmpImported`。解包只写 `/tmp` 之下，拒绝绝对路径与 `..`，路径解析不跟随软链接、不跨挂载点；
5. 替换完成后删除临时目录，旧容器原先停止的新容器也停止。

containerd image store（`docker info` 的 driver-type 为 `io.containerd.snapshotter.v1`）直接生成附带基础层的归档，只做一轮 save；其他存储保留被拒后附带基础层重试。只有基础层另写未压缩副本，上层直接以已解压的归档作为内容来源。各阶段输出开始提示，数据阶段每 30 秒输出已处理字节数与速率。

已停止的旧容器因 bind 源缺失无法启动（`checkBindSources`）、且全部缺失的源都不在新容器的计划挂载中（本次替换去掉它们，如 grant 删除的挂载、已不存在的 CUDA Toolkit）时退回为 `/tmp` 随 commit 保存：规划确认时在 operation 中记录 `tmpInCommit`（`tmpToken` 照常生成，空 token 仍只表示旧版 CLI 的 journal）；确认前不启动容器，`/tmp` 显示为 `unknown (container cannot start; saved with other changes)`，其他变更取 `SizeRw` 全量，临时空间按 `/tmp` 为 0 估算，不足仍在确认前退出；执行时跳过 helper 交付、导出、清空与导入，直接 commit 已停止的旧容器，压平保留 `/tmp`，新容器的 `/tmp` 来自快照层。代价是 `/tmp` 经 commit、save、压平、load 全程，耗时与 v2.9.0 之前相同。被去掉的挂载点若位于 `/tmp` 下，新容器保留 Docker 当初创建的空挂载点目录（root 属主），与 `/tmp` 之外的挂载点随 commit 保留一致；正常转移路径不导出挂载点，不会留下它。缺失的源仍在计划挂载中（`upgrade`、grant 未删除该挂载）或其他原因无法启动时维持原有报错，在确认前退出；运行中的容器不受影响。续做时 operation 未标记 `tmpInCommit`、尚未记录归档也未开始清空，而旧容器此时满足上述条件时，同样改为 `tmpInCommit` 并保存（丢弃未完成的归档）；已记录归档或已开始清空的按上述流程处理，不切换。退回路径失败时旧容器的 `/tmp` 未改动，回滚不导回，只删除新容器并保持旧容器停止。旧版 CLI 忽略 `tmpInCommit`，续做会在启动旧容器时失败，须用当前 CLI 完成。同一替换加入新挂载时，遮挡内容检查因旧容器无法启动而无法完成，新挂载以 `not checked` 列入遮挡确认，不阻止替换（遮挡检查为尽力而为，见 02 `grant apply`）。

失败、SIGINT 或 SIGTERM 时，`/tmp` 已清空而新容器尚未接受则把 tar 导回旧容器的 `/tmp`，恢复运行状态，删除新容器与临时目录；导回失败时保留 tar，错误给出路径与重跑命令。SIGKILL 后重跑同一命令按 operation 续做：先等待 Docker 结束被中断的 commit（旧容器解除暂停），再导回或复用已有归档与 commit。已导入新容器的按原流程续做接受与清理。旧版 CLI 留下的尚未进入 creating 的替换 journal（旧容器未改动，中间镜像仍含 `/tmp`，固定的目标镜像可能是较低的 helper 协议）不续做：规划时忽略该 journal，以配置的镜像重新规划并照常确认；确认后先删除它的中间镜像、清除 journal，再按上述流程执行。已进入 creating 的旧 journal 只能续做，固定镜像的 helper 协议低于 CLI 时拒绝，提示用启动它的 CLI 版本完成后再重跑。跨 epoch 重放不保留 `/tmp`。

容器在 Agentbox 之外被删除时，交互与非交互一样不询问、不自动重建：会话以非零退出码失败，提示该容器的可写层改动已丢失并运行 `agentbox reset`；status 显示 `Environment: unknown (container is missing)` 和同样的说明，不显示版本转换；daemon 错误与身份不符仍是硬错误。写入检查把 active 缺失视为没有容器，HOME 的数据安全仍由实际引用该 HOME 的容器判定。此时 `reset` 没有可丢失的内容，不需要确认。占用空间显示逻辑大小，多个镜像共享层可能重复计数。

普通会话不恢复未完成维护，拒绝不兼容 helper 或旧 schema；可兼容的 revision 和创建参数变化只输出 upgrade 提示。未完成的 create 由任意会话或 `agentbox exec` 恢复，其他命令只恢复自己的操作类型。`--all` 在失败或忙碌后继续处理其他 workspace，任一失败最终退出非零。

## GPU 与 rootless 诊断

`status --details` / `doctor` 展示期望 GPU 为全部/关闭,实际 DeviceRequests 为全部/关闭/不匹配/未知;实际请求与 grant 不符需 `grant apply`。缺少 HostConfig 或 inspect 失败明确记未知,不阻止维护执行时重新检查。驱动对比读取宿主 `/proc/driver/nvidia/version` 与 `run/<container>/gpu-driver`,报告一致/驱动已变化需重启/未知。两者均只读,不运行 `nvidia-smi`、不启动容器或 CUDA 探测,不代表驱动/计算健康。默认 runtime 为 nvidia 或镜像 Config.Env 含 NVIDIA_VISIBLE_DEVICES 时,doctor 警告关闭 grant 仍可能经 NVIDIA runtime 获得 GPU。

rootless daemon 探测失败时,容器用户项为未知并保留 Docker 原因,其余检查继续。rootless proxy 项显示不支持,不检查 sidecar/keeper。创建和维护则在模式无法判定或 rootless proxy 时失败,不猜测用户映射。
