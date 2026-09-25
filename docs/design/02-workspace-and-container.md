# Workspace 与容器

## 1. 路径一致

宿主与容器内 workspace 路径必须完全一致:

```text
Host:       /Users/alice/src/project
Container:  /Users/alice/src/project
```

不映射到 `/workspace`。Linux 中 `/Users/alice/...` 只是普通路径,`-v path:path` 直接可用,父目录由 Docker 自动创建。路径一致避免 ACP cwd translation、diff/diagnostic path mismatch、resume mismatch 等一整类问题。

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
```

`project` 取 canonical root 最后一级目录,sanitize:转换非 `[a-z0-9_.-]` 字符为 `-`、lowercase、限制 32 字符。容器名只为可读性,冲突时由 label 判定。

## 4. Docker labels 是权威 metadata

```text
agentbox.managed=true
agentbox.schema=1
agentbox.workspace=<canonical-path>
agentbox.workspace-id=<full-id>
agentbox.project=<project>
agentbox.profile=<profile>
agentbox.image=<image tag>
agentbox.image-digest=<sha256>
agentbox.created-by=agentbox
```

容器发现一律用:

```text
docker ps -a --filter label=agentbox.workspace-id=<id> --format '{{json .}}'
```

用户 `docker rename` 后仍能正确识别。所有 docker 输出用 JSON 解析,不解析人类可读格式。

不维护 SQLite;Docker labels 加少量 host 状态足够。

## 5. Managed image

* **所有 workspace 共用一个镜像**;
* 镜像由仓库内 `image/Dockerfile` 定义,包含 Claude Code、Codex CLI、statusLine 工具 `ccstatusline`(版本钉死)、`agentbox-exec` wrapper、`tini`(经 `--init` 使用)以及基础开发工具;
* 镜像由 CI 构建(linux/amd64 + linux/arm64)并发布到 GHCR 公开包 `ghcr.io/<owner>/agentbox-base`;`make image` 可本地构建同 tag 产物;
* 当前镜像 tag 与 digest 记录在 `config.toml`,创建容器时写入 label;
* 镜像内 CLI 版本冻结,不存在容器内单独升级;变更只能通过 `agentbox image update` 整体更换镜像,并把现有容器标记为 stale(`agentbox list` 显示,`agentbox rm` 后下次调用重建);
* `agentbox image pull` 预热镜像;首个会话若需拉取镜像,向 stderr 输出进度;
* 约束:镜像内 CLI 不得比宿主 CLI 新(见 `01` 第 8 节)。

## 6. 容器创建参数

```text
docker create
  --name <container>
  --init
  --label ...
  --user <uid>:<gid>            仅 Linux 宿主
  -e HOME=/home/agent
  -e AGENTBOX_MANAGED=1
  -e AGENTBOX_WORKSPACE=<canonical>
  -e AGENTBOX_WORKSPACE_ID=<id>
  -e AGENTBOX_PROJECT=<project>
  -e AGENTBOX_PROFILE=<profile>
  -e AGENTBOX_HOST_PLATFORM=darwin|linux
  -e AGENTBOX_GUEST_PLATFORM=linux
  -v <canonical>:<canonical>
  -v <host-run-dir>:/run/agentbox
  -v agentbox-home-<profile>:/home/agent
  <image> sleep infinity
```

要点:

* **PID 1**:`--init` 提供 tini 收割孤儿;主进程 `sleep infinity` 保持容器 running 以供 exec;
* **运行用户**:镜像默认用户必须非 root(`USER node`,uid/gid 1000)——Claude Code 在 euid=0 下拒绝 `--dangerously-skip-permissions`/`--allow-dangerously-skip-permissions` 并 exit 1,而 AionCore 固定会传后者。macOS 上 OrbStack 做 UID 映射,用镜像默认用户即可;Linux Docker Engine 上必须 `--user $(id -u):$(id -g)`,否则 workspace 内产生 root 文件。镜像需保证 `/home/agent` 对任意 uid 可写,并通过 `HOME` 显式指定,避免 `getpwuid` 失败;
* **`/run/agentbox`** 是宿主目录 `~/.local/state/agentbox/run/<container>/` 的 bind mount,不是 tmpfs,内容随容器 stop/start 保留;`container.json` 在每次 create 与 start 前由宿主写入;
* env 只在 create 时固化,profile 或 metadata 变更需要 recreate。

## 7. 文件系统模型

只 bind mount workspace root 与 `/run/agentbox`。**不**自动挂载 `$HOME`、SSH 目录、cloud credentials、browser profile、keychain。容器自身的 Linux root filesystem 正常可见。

## 8. Agent config 与凭据

* 容器内 `$HOME=/home/agent`,由 **per-profile 共享 named volume** `agentbox-home-<profile>` 承载。Claude 的 `~/.claude`、Codex 的 `~/.codex` 都落在这里,同一 profile 下所有 workspace 共享,会话状态与配置只需维护一份。这是刻意取舍,见 `00` 安全模型;
* 不 bind mount 宿主 `~/.claude`、`~/.codex`、`~/.config`,也不整份复制宿主配置文件;
* 宿主 agent 配置按三类**透传项目**进入容器,均由 Agentbox `config.toml` 的白名单控制,每次 `docker exec` 重新计算:
  1. **环境变量**:`[session.env_passthrough]`,规则与默认白名单见 `03` 第 2 节。Claude 凭据只走这一类,变量值不写进容器 env、label、Docker argv 或日志;
  2. **CLI 配置键**:Claude 从宿主 settings 投影白名单键(8.3 节);Codex 由受限配置桥生成有效配置(8.1 节);
  3. **附属配置文件**:`[[session.files]]` 列出的宿主文件以宿主为准快照进容器 `$HOME`(8.4 节),例如 statusLine 命令 `ccstatusline` 的配置;
* 凭据不经配置键或附属文件透传:Claude 的 `env`、`apiKeyHelper` 等键在硬拒绝表中,Codex 凭据只来自 8.1 节的凭据来源解析;
* MVP 不支持容器内 OAuth 登录、ChatGPT access token 或宿主 Keychain 凭据。订阅额度在容器内不可用。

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

`auth.json` 是密码级文件。读取时必须拒绝 symlink,校验为当前用户所有的 regular file,限制文件大小,并严格解析支持的 JSON 形状。权限宽于 `0600` 时警告但不阻断。不得在日志、错误、argv 或容器持久文件中写入 key。`host` 来源下,如果 `auth.json` 不存在、只含 OAuth token、使用 keyring/内存凭据或出现未知 schema,则在启动 Codex 前给出可操作错误,不做猜测或回退到其他来源。

#### 配置键投影

宿主 `config.toml` 只投影 Agentbox `config.toml` 中 `[session.codex_config] keys` 列出的键,支持点分路径读取嵌套表。默认:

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

值限于 string / bool / integer / string array。以下键即使列入白名单也拒绝:`model_provider`、`model_providers.*`(由下述 provider 收敛单独处理)、`profile`、`profiles.*`、`shell_environment_policy.*`、`mcp_servers.*`、`projects.*`,以及保留给后续容器内审批/沙箱设置层的 `approval_policy`、`approvals_reviewer`、`sandbox_mode`、`sandbox_workspace_write.*`。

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

Agentbox 把投影结果序列化为 Codex `-c key=value` 覆盖,不生成项目级 `.codex/config.toml`,不复制宿主 `config.toml`。模型/provider 投影先于原始参数注入,因此用户在原始命令中显式给出的 `-c`/`--model` 仍可覆盖它;保护内部凭据的 shell 环境排除规则除外,不允许用户取消。

### 8.2 Codex key 进程注入

Agentbox 按 8.1 节解析出 API key 后(`env` 来源取调用环境,`host` 来源取 `auth.json`),在内存中把它作为 `AGENTBOX_CODEX_API_KEY` 的值,按名覆盖写入 docker 客户端环境。容器内该变量只可能来自配置桥:通用透传护栏仍拒绝全部 `AGENTBOX_*`,调用环境中的同名变量只作为 8.1 节的输入被消费,不绕过凭据来源解析(例如只设置 key 不设置 endpoint 时报错,而不是原样转发)。注入必须使用 `03` 第 2 节的 `docker exec -e NAME` 方式,不得把值写入 Docker argv。

Codex 本身需要该变量,但它启动的 shell/tool 子进程不应继承它。AionUI 当前使用 legacy `shell_environment_policy.include_only=[]`,因此 Agentbox 在同一 legacy 机制中强制附加:

```text
-c 'shell_environment_policy.exclude=["AGENTBOX_CODEX_API_KEY"]'
```

在 AionUI 迁移到 `shell_environment_policy.filters` 后,Agentbox 应与之同步迁移,不在同一配置层混用 legacy 数组与新 filters map。

### 8.3 Claude settings 投影

* 输入:宿主 `$CLAUDE_CONFIG_DIR/settings.json`,未设置时 `~/.claude/settings.json`;缺失即空投影。JSON 解析失败不阻断会话:降为警告加空投影,`agentbox doctor` 继续报 fail;
* 只取 `[session.claude_settings] keys` 列出的顶层键,默认 `model`、`statusLine`、`theme`;
* 硬拒绝:`env`、`hooks` 及 hook 相关键、`permissions`、`apiKeyHelper`、`awsAuthRefresh`、`awsCredentialExport`、`otelHeadersHelper`;被拒绝的键与被丢弃的 `statusLine` 只记执行日志 `configWarnings` 并由 `doctor` 提示,不写 CLI stderr(与 `03` 第 2.2 节同一策略);
* 投影写入宿主 `run/<container>/exec/<exec-id>.claude-settings.json`,以 `--settings /run/agentbox/exec/<exec-id>.claude-settings.json` 前置于调用者参数;会话结束后删除,reaper 按 `<exec-id>.*` 兜底清理。内容不进 Docker argv;
* 调用者 argv 自带 `--settings`(扫描到 `--` 为止)时调用者优先:不读宿主 settings 文件、不注入投影,整份让位,并在 stderr 警告被跳过的白名单键名(不含值)。按 `05` 第 2 节记录,AionCore 的 Claude argv 不含 `--settings`,该警告预期不进入 AionUI 会话(待按 AionCore 源码复核);
* `--settings` 层高于容器内用户/项目 settings、深度合并;模型优先级为 `/model` > `--model` > `ANTHROPIC_MODEL` > settings `model`,因此透传 `model` 不覆盖 AionUI 显式指定的模型;
* `statusLine.command` 首个 token 必须是镜像内可解析的裸命令名;引用宿主路径(含 `/`、`~`、`$`)时丢弃 `statusLine`。

### 8.4 附属配置文件

```toml
[[session.files]]
host  = "~/.config/ccstatusline/settings.json"
guest = ".config/ccstatusline/settings.json"   # 相对容器 $HOME
```

宿主每次 exec 前把文件快照到 `run/<container>/files/snapshots/<exec-id>/`,并写版本化清单 `exec/<exec-id>.files.json`(`version` 与 `agentbox-exec --aux-protocol` 对齐;当前协议为 2)。容器内 `agentbox-exec` 在启动 CLI 前原子复制到 `$HOME/<guest>`。会话结束后清理该次快照,shim 意外退出时由 reaper 清理。`guest` 必须是相对路径且不得用 `..` 逃逸;若 `$HOME` 内的父目录是符号链接,复制与删除会按正常文件系统语义跟随它。

宿主为准的范围:

* 宿主上**存在**的文件:下次 exec 覆盖容器 `$HOME` 内同路径副本;
* 曾经快照过、宿主现已删除的文件:尽力删除。`files/markers/` 下的独立标记保留,每次 exec 都在清单中带 `remove`,直到某次会话确认容器内 wrapper 协议一致且已运行,才删除该标记。并发会话只可清除自己观察到的标记;
* 宿主从未提供过的路径,或已从 `[[session.files]]` 移除的条目:容器 `$HOME` 内已有文件保持不动。

协议探测对**运行中的容器**执行 `docker exec <container> agentbox-exec --aux-protocol`(而非镜像 tag:`agentbox image update` 后未重建的 stale 容器仍是旧 wrapper),结果缓存在 `run/<container>/aux-protocol`,容器 create/start 时丢弃。协议不一致时会话在 stderr 警告附属文件不会安装;探测失败单独警告且不缓存。`doctor` 对镜像 tag 做同样检查,不一致时报 fail。

## 9. Provisioning 流程

```text
resolve cwd → canonicalize → 匹配 managed root → resolve profile
↓
计算 workspace-id / container name
↓
acquire flock ~/.local/state/agentbox/locks/<workspace-id>.lock
↓
docker ps -a --filter label=agentbox.workspace-id=<id>
    不存在 → 写 container.json → docker create → docker start
    已停止 → 写 container.json → docker start
    运行中 → reuse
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

用户正常只需 `agentbox manage .`,不需要手动 `docker run`。

## 10. Container metadata

`/run/agentbox/container.json`:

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
  "guestPlatform": "linux"
}
```

不写入 API key、token、prompt、conversation content。

## 11. 生命周期

* 容器长期存在,会话退出不删除,idle 时保持 running;
* 暂无自动 GC,用户手动 `agentbox stop/rm`;
* workspace 改名或移动后 hash 变化,新路径生成新容器,旧容器 label 中的路径不再存在,`agentbox list` 标记为 `orphan`,由 `agentbox rm` 清理;
* 后续可加 idle stop、prune。

## 12. Profiles

第一版只有 `default`。profile **名**参与 identity hash;profile 内容摘要记录在 label `agentbox.profile-digest`,变更时 `list` 标记 stale,不自动 recreate。

未来 profile 可决定镜像、network(`offline` = `--network none`)、GPU、设备、extra mounts、env、资源限制。不实现 profile DSL。

## 13. 并发

同一 workspace 允许多个会话同时 `docker exec` 进入同一容器。容器与会话是 1:N。首次创建的 race 由第 9 节的 flock 处理,不引入 daemon。

## 14. Docker / OrbStack

第一版直接调用 `docker` CLI,不引入 Docker SDK。兼容 OrbStack、Docker Desktop、Linux Docker Engine、rootless Docker。未来需要 event subscription 或高频 inspect 时再考虑 API。
