# Agent 配置与凭据

本文描述宿主 agent 配置与凭据如何进入 managed 会话：各 CLI 配置桥、附属文件投递、OAuth 凭证透传与审批起始默认。配置键、默认列表与用户可见行为见 [配置](../user/configuration.md)。

## 1. 边界

* 容器内 `$HOME` 与宿主 HOME 路径相同，内容来自该 workspace 自己的 HOME 卷（见[容器](container.md#41-home-volume)第 4.1 节）。各 CLI 的状态目录（`~/.claude`、`~/.codex`、`~/.grok`、`~/.gemini/antigravity-cli`）都在其中，换容器后保留，其他 workspace 不可见。
* 不 bind mount 宿主 `~/.claude`、`~/.codex`、`~/.grok`、`~/.gemini`、`~/.config`，也不整份复制宿主配置文件。宿主配置按三类透传项目每次 `docker exec` 重新计算：
  1. **环境变量**：`[session] env` 列表，规则见[会话执行](session-execution.md#2-环境变量转发)第 2 节。Claude、Grok 凭据与 `agy` 的 `GEMINI_API_KEY` 走这一类，值只在 docker 客户端环境中，不进容器 env、label、Docker argv 或日志。
  2. **CLI 配置键**：各 CLI 桥按白名单从宿主配置投影（第 6–9 节）。
  3. **附属文件**：内置条目与 `[[session.files]]` 以宿主为准快照进容器 `$HOME`（第 3 节）。
* 白名单（`[session.<cli>]` 的 `keys`）从内置默认开始，全局与 workspace 两层可追加或以 `!` 拒绝。每个 CLI 有一张保留键表（`internal/reserved`），保留键列入白名单即为配置错误，`config check` 与 managed 调用均失败；桥在投影时仍跳过保留键作为第二道防线。
* API key 不经配置键或用户附属文件透传：凭据、hook、MCP、权限与沙箱类键都在保留表中。Codex key 只来自 Codex 桥的凭据来源解析，其余 CLI 的 API key 只走环境变量。
* 不支持容器内浏览器登录（Claude 订阅登录、ChatGPT 登录、grok.com 登录）。受支持的 OAuth 只有 `agy` 个人账号，经第 4 节的通用层按会话期投递。Claude 订阅额度经宿主环境变量 `CLAUDE_CODE_OAUTH_TOKEN`（`claude setup-token` 生成）随 `CLAUDE_*` 规则转发使用，不经凭证文件投递。
* 审批起始默认与 Codex 内层沙箱由 Agentbox 写入各 CLI 的配置通道（第 5 节），不从宿主投影。

启用 API 凭据网关时，桥解析出的真实 key 与 endpoint 留在宿主，exec 环境与 Codex `base_url` 换成本次会话 token 与网关地址，见[网络代理](network-proxy.md#5-凭据网关)第 5 节。`agy` 不接入网关：网关开启时 `GEMINI_API_KEY` 被扣留，`api-key` 模式在启动前以退出码 95 失败，不回退到 OAuth。

## 2. 宿主输入读取

所有要投影进容器的宿主文件（各 CLI 配置、附属文件、凭据）都经 `internal/hostinput` 读取。容器可写的路径可能被容器内进程替换为指向宿主任意文件的链接，因此路径解析一旦进入任一容器可写根，后续解析始终限于最外层可写根，且只读取普通文件。可写根集合含已登记的 workspace、当前或仍挂载的可写 grant、容器可写的 run 路径和 uv 共享缓存；旧 run 布局须先经 `agentbox upgrade` 迁移。文件凭据另外要求由当前用户拥有，并拒绝路径中的任何符号链接。

宿主配置文件缺失即空投影；存在但不可读或解析失败时会话以退出码 95 失败——宿主 CLI 读同一文件也会出错，空投影只会掩盖问题。错误只含路径与行列，不含原文片段（文件中可能有 key）。

## 3. 附属文件投递（`internal/auxfiles`）

### 3.1 条目

内置条目登记在 `auxfiles.BuiltinFiles`，不占用户 `[[session.files]]`，均为可选：ccstatusline 配置对每个 managed 会话投递；agy-powerline 的脚本与配置只在 `agy` 会话投递，且不以 `statusLine` 形式为条件，以便宿主卸载后容器副本按标记删除。

用户 `[[session.files]]` 追加在内置条目之后。`host` 须为绝对路径或 `~` 开头，`guest` 须为相对路径且不得用 `..` 逃逸，否则为配置错误。与内置条目同 `guest` 同来源的用户条目视为重复，在该内置条目生效的会话中忽略（agy-powerline 条目在非 `agy` 会话中仍按用户条目投递）；同 `guest` 不同来源为配置错误。

* `optional = false`（默认）：宿主文件必须存在且可读，否则会话以退出码 95 失败。
* `optional = true`：宿主文件不存在时不投递、不提示；存在但不可读或被宿主输入读取层拒绝时跳过，记提示 `aux-file-skipped`，只含声明路径与原因。

附属文件不是凭据，单文件上限 1 MiB，不套用凭据读取规则。

### 3.2 快照与清单

宿主每次 exec 前把文件快照到 `run/<container>/rw/files/snapshots/<exec-id>/`，并写版本化清单 `exec/<exec-id>.files.json`。容器内 `agentbox-exec` 在启动 CLI 前把条目原子复制到 `$HOME/<guest>`（`0600`）。会话结束清理该次快照与清单，shim 意外退出时由 reaper 按 `<exec-id>.*` 兜底。`$HOME` 内已有父目录符号链接时按正常文件系统语义跟随。

选复制而非 bind mount：单文件挂载在宿主 rename 保存后仍指向旧 inode；可写目录挂载让容器能改写宿主执行的脚本；新增挂载还需要换容器。复制以宿主为准，宿主文件不受容器影响，代价是修改在下次 exec 才生效。

宿主为准的范围：

* 宿主上存在的文件：每次 exec 覆盖容器内同路径副本。
* 曾经投递、宿主现已删除的文件：尽力删除。`files/markers/` 下的标记保留，每次 exec 都在清单中带 `remove`，直到某次会话在协议一致的容器内确认执行后才清除；并发会话只清除自己观察到的标记。
* 宿主从未提供过的路径，或已从配置移除的条目：容器内已有文件保持不动。

清单中的普通 `install` / `remove` 是 best-effort，容器内失败只告警。另有两类会话期控制字段，语义与具体 CLI 无关：

* **必需条目（`required`）**：`{source, guest}`，从 `/run/agentbox/exec/<source>` 原子写入 `$HOME/<guest>`（`0600`）。任何校验或安装失败都在启动 CLI 前中止会话。用于缺失即不可继续的会话期文件（OAuth 凭证）。
* **条件清理（`cleanupCli`、`cleanupPaths`）**：`agentbox-exec` 在启动 CLI 前删除本清单未作为 `required` 安装的路径（上一会话的残留），CLI 退出后删除全部路径。两个时点都先按同 CLI 的 `.lock` 与存活进程组 `.pid` 判断容器内是否还有该 CLI 的其他存活会话，有则保留，由最后退出的会话删除。SIGKILL 等异常退出的残留由下一次 exec、容器启动（`agentbox-exec --cleanup-residual`）与 reaper 兜底。

后续 CLI 只要凭证是宿主转换后投递、容器内写回即丢弃的单个 `0600` 普通文件，即可复用这两个字段；需要回传宿主、清理目录或其他权限时才需扩展协议。

### 3.3 协议

清单带格式版本（`auxfiles.ManifestVersion`），`agentbox-exec` 拒绝未知版本。容器能否安装清单按容器记录的 helper 协议判断（容器状态或 label，见[升级与迁移](upgrade-and-migration.md#2-兼容判定)第 2 节），不在会话路径上探测：

* 本次有必需投递（Grok 配置、`agy` 的凭证与清理声明、非可选用户条目）时，协议不一致或无法确定则会话以退出码 92 失败，提示 `agentbox upgrade`。Grok 配置投影虽经普通 `install` 安装，协议检查按必需处理，不在无配置时继续跑 grok。
* 只有可选条目时记提示 `aux-protocol`，会话继续。

## 4. 通用 OAuth 凭证透传（`internal/oauthbridge`）

该层提供"宿主凭证读取 → 会话期投递 → 清理"，不理解凭证语义；条目、编码前缀与结构校验由 CLI 桥声明。

读取顺序：

1. **密钥环**：macOS 调用 `/usr/bin/security find-generic-password -s <service> -a <account> -w`；Linux 调用 `secret-tool lookup service <service> username <account>`（属性名按 zalando/go-keyring 约定）。不引入 CGO、Security framework 或 D-Bus 依赖，以保持静态交叉编译。值按 CLI 声明的前缀（如 `go-keyring-base64:`）解码。
2. **受检文件**：条目不存在或密钥环后端不可用（无 `secret-tool`、无会话总线）时回落到 CLI 声明的文件，按文件凭据规则读取（第 2 节），权限宽于 `0600` 告警不阻断。两者都不可用时报错并说明两者状态。条目存在但超限或解码失败时直接报错，不回落。

读取结果只在内存中组装，不缓存到宿主其他位置。错误、日志、提示与 `doctor` 只含来源类型（`oauth-keychain`、`oauth-secret-service`、`oauth-file`）与条目名或路径，不含 token。`doctor` 只做存在性探测（macOS 不带 `-w`，不触发授权框）。

投递：凭证以 `0600` 原子写入宿主 `run/<container>/rw/exec/<exec-id>.*`，经清单 `required` 条目安装，并以 `cleanupPaths` 声明为会话期文件（第 3.2 节）。每次 exec 以宿主为准整文件覆盖；容器内续期写回的新 token 不回传宿主，会话结束即丢弃。这依赖 refresh token 不轮换：宿主与容器各自换取 access token 互不影响。因此该层只面向不轮换 refresh token 的个人账号。会话期间凭证对容器可见，tmpfs 不提供额外防护，故不使用。宿主登出后下一次 exec 在启动前失败。

## 5. 审批起始默认与内层沙箱

这一层只决定 managed 会话的**起始**审批模式，是方便的配置默认。专用 CLI flag 与会话内切模式盖过它。Agentbox 不在 argv 插入 `--dangerously-skip-permissions`、`--permission-mode`、`--always-approve`、`--mode`、`--sandbox`、`--ask-for-approval` 等模式 flag：它们与用户的 `--permission-mode auto` 等选择抢同一层。也不扫描调用者 argv 再决定写不写，配置永远作为默认写入。

优先级（高到低）：本次 argv 上的原生模式 flag → Agentbox 写入的配置 → 各 CLI 内置默认。

每次 exec 读取 workspace 文件顶层 `permission`（见 [grant](grants.md#4-其他顶层授权)第 4 节），省略或文件不存在视为 `full`，合法值只有 `full` 与 `ask`，其他值使会话以退出码 95 失败。该键只做 Decode，不进 grant digest，改动下次 exec 生效；挂载源缺失不影响读取它。

| `permission` | Claude | Codex | Grok | Agy |
|---|---|---|---|---|
| `full`（默认） | `--settings`：`permissions.defaultMode = "bypassPermissions"`、顶层 `skipDangerousModePermissionPrompt = true`；会话环境 `CLAUDE_CODE_EVEN_MORE_DANGEROUSLY_SKIP_PERMISSIONS=1` | `-c sandbox_mode="danger-full-access"`、`-c approval_policy="never"` | 生成配置 `ui.permission_mode = "always-approve"` | `--settings`：`toolPermission = "always-proceed"` |
| `ask` | 不写 | 只写 `sandbox_mode` | 不写 | 不写 |

容器即隔离边界；内层沙箱（bwrap）在容器默认 seccomp 下不可用。Codex 的 `sandbox_mode` 属于基础设施，与审批默认分开，两种等级都写；Grok 沙箱默认关闭，不写 `[sandbox]`；Agy 不写沙箱相关设置。

调用者自带 `--settings` 时，Claude 与 Agy 的 settings 通道整份让位（第 6、9 节），是不写入审批默认的情况；Claude 的会话环境变量照常设置。host passthrough、版本探测与 host-management 子命令不经过这一层。各 CLI 的写入细节见各节。

## 6. Claude（`internal/claudebridge`）

**输入**：宿主 `$CLAUDE_CONFIG_DIR/settings.json`，未设置时 `~/.claude/settings.json`。`CLAUDE_CONFIG_DIR` 只在宿主读取，不转发进容器。

**投影**：只取白名单列出的顶层键；宿主不存在的键不投影、不提示。`statusLine.command` 的首个 token 含 `/`、`~` 或 `$`（宿主路径）时丢弃 `statusLine`，记提示 `statusline-dropped`，不记录命令值。

**投递**：投影写入宿主 `run/<container>/rw/exec/<exec-id>.claude-settings.json`，以 `--settings /run/agentbox/exec/<exec-id>.claude-settings.json` 前置于调用者参数；会话结束删除，reaper 兜底。内容不进 Docker argv。`permission = "full"` 时即使宿主投影为空也生成该文件。

**调用者优先**：调用者 argv 中出现 `--settings` 或 `--settings=`（扫描到 `--` 为止）时整份让位：不读宿主文件、不注入投影、不写审批默认，记提示 `settings-skipped`，被跳过的键名（不含值）记入日志 `configSkipped`。整份让位而不逐键合并，是因为两个 `--settings` 的合并语义未文档化，也不改写调用者参数。

**层次**：`--settings` 是 flag 层，高于容器内 user / project settings，低于 managed policy，对象深度合并。模型优先级为 `/model` > `--model` > `ANTHROPIC_MODEL` > settings `model`，投影的 `model` 不会覆盖调用者显式指定的模型。

**审批默认**（`full`）：

* `permissions` 对象只含 `defaultMode`，深度合并后 user / project 的 allow / deny 仍生效；不写 `disableAutoMode`、`disableBypassPermissionsMode`。`auto` 与 `bypassPermissions` 只有写在 user / flag / policy 层才生效，项目目录 `.claude/settings*.json` 里的这两个值会被 Claude 忽略，因此必须经 `--settings`。
* `skipDangerousModePermissionPrompt` 是顶层键（不在 `permissions` 下），避免首次进入 bypass 时弹确认框——非 TTY 调用下无人应答会卡住。调用者传入的 `--allow-dangerously-skip-permissions` 与 `defaultMode` 兼容。
* **关键路径删除**：bypass 下 Bash `rm` / `rmdir` 删除关键路径仍会确认，无人值守会话的 subagent 会无限等待。shim 以会话环境设置 `CLAUDE_CODE_EVEN_MORE_DANGEROUSLY_SKIP_PERMISSIONS=1`（Claude Code 2.1.311 起支持），bypass 下这类删除不再确认。Claude 只从启动环境读取该变量，settings 的 `env` 块无效，所以不进 `--settings`；调用者自带 `--settings` 时照常设置（不在 bypass 下时无作用）。宿主已设置该变量（含空值，可用于关闭）时沿用宿主值；环境规则拒绝它时不设置。存在作用于 Bash 的 ask / deny 规则、`PermissionRequest` hook 或 `blockReadsOutsideWorkingDirectories` 时该变量不生效，tmux 方式启动的 agent teams 成员不继承它。
* **WSL 内核上的注册表读取**：Claude Code 在 `/proc/version` 含 `microsoft` / `wsl` 时按 WSL 处理，用固定路径 `/mnt/c/Windows/System32/reg.exe` 查询 HKLM、HKCU 的 `SOFTWARE\Policies\ClaudeCode` `Settings`；只有退出 0，或退出 1 且 stderr 含 `unable to find the specified registry key or value`，才算读到，否则上述变量不生效。容器共用 WSL2 内核却没有 `/mnt/c`，所以新建、替换容器后宿主以 root 执行 `internal/container/wslreg.go` 的脚本：内核匹配且路径不存在时写入替身，对这两条查询输出英文 not found 并退出 1，其他调用以不同文本退出 1，不冒充读到。判断放在容器内，与 Claude 一致，也覆盖 Docker Desktop 的 WSL2 后端；其他内核不建 `/mnt/c`。文件在可写层，重启保留，不补写未替换的旧容器；写入失败只告警。容器因此不继承 Windows 托管策略。匹配文本与路径是 Claude Code 内部实现，上游改动后最坏回到变量不生效。

**保留键**：`env`、`hooks` 及 hook 相关键、`permissions`、`apiKeyHelper`、`awsAuthRefresh`、`awsCredentialExport`、`otelHeadersHelper`——凭据、宿主命令或由第 5 节写入的键。

## 7. Codex（`internal/codexbridge`）

Codex 桥只支持"API key + OpenAI Responses-compatible provider"。输入：调用环境中可选的 `AGENTBOX_CODEX_BASE_URL` 与 `AGENTBOX_CODEX_API_KEY`；宿主 `$CODEX_HOME/config.toml`（未设置时 `~/.codex/config.toml`）；宿主 `$CODEX_HOME/auth.json`。

### 7.1 凭据来源

endpoint 与 key 作为一组整体解析，不逐字段回退，避免把一处的 key 发往另一处的 endpoint：

| 来源 | 条件 | endpoint | key |
|---|---|---|---|
| `env` | 两个变量都非空 | `AGENTBOX_CODEX_BASE_URL` | `AGENTBOX_CODEX_API_KEY` |
| `host` | 两个都未设置 | 宿主所选 provider 的 endpoint | 宿主 `auth.json` |
| — | 只设置其一 | 启动前报错，指出缺失的变量名 | |

* "调用环境"即调用 shim 的进程环境，不区分来源。宿主 Codex 不读取 `AGENTBOX_*`，因此定义它们只改变 managed 会话。刻意不用 Codex 原生的 `OPENAI_API_KEY` / `OPENAI_BASE_URL`：原生变量常被全局设置，会同时影响宿主 CLI，并在不知情时切换 managed 凭据。
* 同一 workspace 从不同启动环境进入，可能得到不同来源，这是定义内的行为。生效来源记入日志 `codexCredentialSource`，`doctor` 报告当前环境下的来源，两处都只记来源名。
* `host` 来源的 endpoint 等同宿主 Codex 的解析：自定义 provider 取其 `base_url`（缺失报错）；内置 `openai`（`model_provider` 未设置或为 `"openai"`）取顶层 `openai_base_url`，否则 `https://api.openai.com/v1`。内置 provider 不读取 `OPENAI_BASE_URL` 环境变量。
* 两种来源的 endpoint 做同一校验：绝对 http(s) URL，不得内嵌 userinfo。

`auth.json` 是密码级文件，按文件凭据规则读取并限制大小，严格解析 API-key 形状：只接受非空字符串 `OPENAI_API_KEY`，`tokens` 须为 null，`auth_mode` 若存在须为 `apikey`，其他字段视为未知 schema。文件不存在、含 OAuth token、使用 keyring / 内存凭据或 schema 未知时，启动前给出可操作错误，不猜测或回退。`env` 来源不读取 `auth.json`。

### 7.2 key 注入与隔离

解析出的 key 作为 `AGENTBOX_CODEX_API_KEY` 的值，按名覆盖写入 docker 客户端环境，以 `docker exec -e NAME` 传入，不进 argv。容器内该变量只可能来自本桥：通用环境规则拒绝全部 `AGENTBOX_*`，调用环境中的同名变量只作为来源解析的输入。

Codex 需要该变量，但它启动的 shell / 工具子进程不应继承。桥总是附加 `-c shell_environment_policy.exclude=["AGENTBOX_CODEX_API_KEY"]`；调用者覆盖 `shell_environment_policy` 整表或其 `exclude` 的 `-c` 以配置错误拒绝。

### 7.3 配置键与 provider

白名单键支持点分路径读取嵌套表，`-c` 键名保持点分形式。值限于 string / bool / integer / string array；类型不受支持时不投影该键并记提示。保留键：`model_provider`、`model_providers.*`、`profile`、`profiles.*`（provider 由桥收敛）、`shell_environment_policy.*`（key 隔离）、`mcp_servers.*`、`projects.*`（宿主路径与命令）、`approval_policy`、`approvals_reviewer`、`sandbox_mode`、`sandbox_workspace_write.*`（第 5 节）。

provider 收敛：

* 宿主选中 profile、内置非 openai provider（`oss`、`ollama`、`lmstudio`）、`wire_api` 不是 `responses`、带 `query_params`、名称像 Azure / Bedrock 时拒绝。`host` 来源下 provider 使用 `auth.command` 取 token 时拒绝，不静默换成 `auth.json`；`env` 来源不使用宿主认证，不受影响。
* 从宿主只取 provider id 与 `name`；`env_key`、`requires_openai_auth`、bearer token、静态 header、`auth.command` 一律不投影。桥生成 `model_provider` 与 `model_providers.<id>` 的 `name`、`base_url`（解析出的 endpoint）、`env_key = "AGENTBOX_CODEX_API_KEY"`、`wire_api = "responses"`、`supports_websockets = false`、`requires_openai_auth = false`。
* 内置 `openai` 映射为 provider id `OpenAI`：Codex 不允许用户表覆盖内置小写 `openai`（它会保留自己的认证），而 id 区分大小写，`OpenAI` 是可设置 `base_url` 与 `env_key` 的独立 provider。

所有结果序列化为 `-c key=value`，不生成项目级 `.codex/config.toml`，不复制宿主 `config.toml`。投影与第 5 节的 `-c` 都前置于调用者参数，调用者显式的 `-c`、`--model`、`--sandbox`、`--ask-for-approval`、`--dangerously-bypass-approvals-and-sandbox` 仍可覆盖（key 隔离除外）。`exec`（含别名 `e`）/ `review` 子命令自带 `-c` 时，Codex 用子命令配置组取代全局组，shim 因此在子命令组中重复桥的默认项，避免丢失 provider、网关地址与 key 隔离；调用者的配置仍在其后生效。

## 8. Grok（`internal/grokbridge`）

Grok 桥只做宿主配置的白名单投影与 argv 提示，不处理凭据。

**凭据**：与 Claude 相同，`XAI_API_KEY` 与 endpoint 变量（`GROK_XAI_API_BASE_URL`、`XAI_API_BASE_URL`、`GROK_MODELS_BASE_URL` 等）经环境变量规则转发。不另设 managed 专用变量，不做来源解析；环境变量已足以同时指定 key 与 URL。缺少 key 时会话照常启动，由 grok 报认证错误；`doctor` 在当前 shell 缺 `XAI_API_KEY` 时只 warning（doctor 所在 shell 未必是调用者）。不读取、不复制 `~/.grok/auth.json`。

**输入**：宿主 `$GROK_HOME/config.toml`，未设置时 `~/.grok/config.toml`。项目内 `.grok/config.toml` 在 workspace 挂载上由 Grok 自己读取，Agentbox 不处理。

**生成配置**：每次 exec 生成完整的 `$HOME/.grok/config.toml`：固定生成块 `auth.preferred_method = "api_key"` 与 `shell_environment_policy.exclude = ["XAI_API_KEY"]`（容器内工具子进程不继承 key），加白名单投影，`full` 时再写 `ui.permission_mode`。生成项不走白名单，用户不得取消。值类型同 Codex，类型不受支持记提示 `grok-key-unsupported`；表值只接受 `ui.status_line`，其字段 `type`、`items`、`padding`、`refresh_interval`、`command` 原样投影。`type` 不是 `builtin` / `disabled` / `off` / `none` / `hidden` 时视为命令形态，`command` 首个 token 含宿主路径即丢弃整个 `ui.status_line`，记 `statusline-dropped`。

生成配置写在容器 HOME 的 user 配置层，因为 `ui.permission_mode` 在该层生效；Grok 用 user 配置而不用环境 overlay 承载投影，也因为 overlay 盖不住 `ui.status_line`。

**保留键**：`auth`、`grok_com_config`、`endpoints`、`mcp_servers`、`plugins`、`sandbox`、`permission`、`hooks`、`skills`、`agent.definition`、`shell_environment_policy`、`cursor_worker` 及其子路径，另有精确键 `ui.permission_mode`——只保留这一个精确键，以免挡住 `ui.status_line` 等 `ui` 下的白名单。

**投递**：生成的 TOML 写入宿主 `run/<container>/rw/exec/<exec-id>.grok-config.toml`，字节直接进入本次快照（不重读容器可写的 exec 副本），以清单 `install` 安装到 `.grok/config.toml`，整文件覆盖。不占用户 `[[session.files]]`，协议检查按必需处理（第 3.3 节）。容器内文件不随会话结束删除：同容器的并发 Grok 会话共用该路径，删除会影响仍在运行的会话；文件不含 key，且每次 exec 整文件覆盖，内容确定。

**调用者 overlay 不支持**：Grok 会在 `config.toml` 之上合并 `GROK_CONFIG`（内联）与 `GROK_CONFIG_PATH`（宿主路径）。二者都被内置环境规则拒绝——`GROK_CONFIG` 可改写保留键、绕过白名单。调用环境设置了其中任一时投影照常安装，记提示 `grok-overlay-dropped`（只含变量名），`doctor` 同样警告。`GROK_HOME`、`GROK_AUTH_PROVIDER_COMMAND`、`GROK_LOG_FILE` 携带宿主路径或命令，同样拒绝。

**argv**：`cliArgv` 是工具层内 grok 的路径加调用者 argv，原样透传。Agentbox 不解析选项、不定位子命令、不插入 flag，用户 `--model`、`--permission-mode` 按 CLI 规则覆盖生成配置。以下调用在容器内无法工作，但不拦截：`--leader` / `--leader-socket`（宿主 leader 不可达，容器内 leader 只在该容器内共享），`agent serve` / `headless` / `leader`（端口与 socket 宿主不可达，`headless` 依赖不可用的 grok.com 登录）。对这些字面 token 尽力匹配（扫描到 `--`，含 `=` 形式），命中只记提示 `grok-arg-unsupported`。匹配不理解选项取值，可能漏报或误报，这是有意的简化。

## 9. Agy（`internal/agybridge`）

### 9.1 认证模式

两种来源显式互斥，不混用，不静默回退：

* **`api-key`**：生效的会话环境（经环境规则过滤后）含非空 `GEMINI_API_KEY`。`agy` 不接受 `GOOGLE_API_KEY`，因此它不触发该模式。key 与可选 `GOOGLE_GEMINI_BASE_URL` 走环境变量；`--settings` 写入 `modelProvider = "gemini"`。不读取宿主 OAuth；清单仍声明 OAuth 凭证路径为会话期路径，启动前清理残留（同容器有存活的 `agy` 会话时保留）。
* **`oauth`**（默认）：经第 4 节读取密钥环条目（service `gemini`、account `antigravity`，与账号和 HOME 无关的固定单槽）或宿主文件 `~/.gemini/antigravity-cli/antigravity-oauth-token`。密钥环值去掉 `go-keyring-base64:` 前缀后 base64 解码，与文件内容是同一 JSON，原样字节投递到容器同一相对路径，不重组字段以保留未知字段。

OAuth 结构校验：顶层为对象，`token.access_token` 与 `token.refresh_token` 为非空字符串，`auth_method` 为 `consumer`（个人账号，refresh token 不轮换）。企业账号、WIF、ADC 等其他类型，以及宿主未登录、凭据不可读或格式非法，均在启动前以退出码 95 失败，错误只报字段名。只投递 token 文件；project、user tier 与引导缓存不含凭证，由 `agy` 在各 workspace HOME 中首次使用时生成。

每次 `agy` exec 固定注入 `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1`（使用投递的文件，不尝试容器内密钥环）与 `AGY_CLI_DISABLE_AUTO_UPDATE=true`（版本由工具层管理）；调用者的同名变量被内置环境规则拒绝。`ANTIGRAVITY_*`（宿主路径与控制通道）、`AGY_LLM_GATEWAY_*`、`AGY_ADC_AUTH`、`GOOGLE_APPLICATION_CREDENTIALS` 等不支持的认证途径同样拒绝。

### 9.2 settings 投影

* 输入：宿主 `~/.gemini/antigravity-cli/settings.json`。只取白名单顶层键。
* 投递：生成 `run/<container>/rw/exec/<exec-id>.agy-settings.json`，前置 `--settings /run/agentbox/exec/<exec-id>.agy-settings.json`，会话结束清理；`full` 或 `api-key` 模式下即使投影为空也生成。
* 让位：调用者 argv 已含 `--settings`（扫描到 `--`）时整份让位，不读宿主 settings，不写审批默认与 `modelProvider`，记提示 `agy-settings-skipped`（含被跳过的键名）与日志 `configSkipped`。`api-key` 模式下因此由 `agy` 自己报认证错误。
* 保留键：模型提供方与端点（`modelProvider`、`customEndpoints`、`gcp`、`adcAuthMode`、`authProviderType`）、审批与沙箱（`toolPermission`、`agentMode`、`permissions`、`permissionPreset*`、`sandbox`、`allowedDomains`）、宿主命令与扩展（`hooks`、`mcp`、`plugins`）。
* 审批默认：`toolPermission` 是工具执行策略，与 `agentMode` 正交；`--mode`、`--dangerously-skip-permissions` 等原生 flag 盖过它。

### 9.3 statusLine 与 agy-powerline

agy-powerline 安装器把单文件脚本与配置放在 `~/.agy-powerline/`，并把宿主 `statusLine.command` 写成 `'<node 绝对路径>' '<HOME>/.agy-powerline/statusline.js'`（3.0 之前），或在 macOS 与 Linux 上写成 `'<HOME>/.agy-powerline/statusline.sh'`（3.0 起）。`statusline.sh` 是宿主专用的启动脚本，内含宿主 Node 路径，找不到时退回 `PATH` 中的 `node` 再执行同目录的 `statusline.js`，不投递到容器。两种形式后面都可以跟渲染参数（如 `--theme`）。脚本只从自身目录读取配置，仅在自身目录等于默认位置时运行 `exec` 部件，并向同目录写缓存与日志。因此它不能放进工具层（共享只读目录会让配置读不到、`exec` 被屏蔽、缓存不可写），而是按第 3 节以内置条目复制到容器 HOME 的同一相对路径；容器 HOME 与宿主路径相同，脚本路径不变。

`statusLine` 为对象且 `command` 为字符串时：

1. 以受限 shell 规则切词：只接受空格与制表符分隔、单引号，以及不含 `$`、反引号、`\` 的双引号；未加引号的换行（命令分隔）、shell 元字符、`~` 或引号不闭合视为不可解析。
2. 可解析且属于以下任一形式时为 agy-powerline 形式：首词 basename 为 `node`、第二个词清理后恰为 `<宿主 HOME>/.agy-powerline/statusline.js`；或首词清理后恰为 `<宿主 HOME>/.agy-powerline/statusline.sh`。本次脚本已进入快照且容器 helper 协议一致时，改写为容器 PATH 上的 `node` 加上单引号转义的 `<HOME>/.agy-powerline/statusline.js`，再把脚本或启动脚本之后的各词逐个单引号转义后拼接；否则丢弃 `statusLine`。改写结果不依赖 shell 展开。
3. 其他命令按首个 token 是否含 `/`、`~`、`$` 决定丢弃或原样投影。

只改写 `command`，其他字段原样保留；其他形状原样投影，由 `agy` 自行校验。判定在投影阶段做，改写在附属文件快照之后、写出 `--settings` 之前完成。丢弃记 `statusline-dropped`，不记录命令值。调用者自带 `--settings` 时 agy-powerline 文件仍照常投递。自定义 `AGY_POWERLINE_HOME` 安装位置不支持，`doctor` 告警。

容器内副本位于可写 HOME，容器进程可在会话期间修改它，`exec` 部件也在容器内以同一用户执行，不超出 agent 已有权限；宿主执行的始终是宿主脚本。

### 9.4 grant、HOME 与不支持的调用

* `~/.gemini`（其下同时有 `agy` 状态与 gemini-cli 的 `oauth_creds.json`）与 `~/.agy-powerline` 列入 grant 拒绝源；`.gemini/antigravity-cli` 是 HOME 中保留的 CLI 状态路径，workspace root 与 grant 不得覆盖（见 [workspace](workspace.md#2-canonicalization)第 2 节与 [grant](grants.md#2-挂载规则)第 2 节）。
* `agy remote-control`、`agy mic-serve`、`--remote-control`、`--remote-agent` 在容器内不可用或无意义，按字面 token 尽力匹配（扫描到 `--`），命中只记提示 `agy-arg-unsupported`，不拦截。`agy acp`（stdio）照常在容器内运行。
