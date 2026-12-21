# 配置

## 全局配置

`agentbox setup`（安装脚本最后调用）在首次安装时生成注释形式的全局配置模板 `config.toml`，再次安装不会覆盖已编辑的配置。

```sh
agentbox config edit     # 编辑，退出后自动 check
agentbox config path     # 显示路径，手动编辑后运行 agentbox config check
agentbox config check    # 校验
agentbox config show     # 显示生效配置，并标出默认值或文件来源
agentbox config apply    # 应用代理配置变更，见下文
```

配置错误时 managed 会话以状态码 95 退出，并提示 `agentbox config check` 。workspace 文件中的会话列表有误时，运行 `agentbox doctor` 查看对应文件。

GPU 注入方式 `[gpu] inject`（`"toolkit"` 或 `"cdi"`）也在全局配置中设置，见 [GPU](gpu.md#注入方式全局配置-gpu-inject)。

### managed 镜像 `[image]`

发布版 CLI 默认使用与其版本对应的 base 镜像（见 [安装](install.md#版本号与环境)），一般无需设置。需要改用镜像站、私有仓库副本或自建镜像时：

```toml
[image]
tag = "registry.example/agentbox-base:e2-r5"
digest = "sha256:..."   # 可选：固定到不可变 digest
```

* 设置 `digest` 后按 digest 引用镜像，`tag` 只提供仓库名；`digest` 也可写成完整的 `仓库@sha256:...`。
* 该镜像用于 `agentbox pull`、新建容器、`reset` 与 `upgrade`。修改后 `config edit` 会提示运行 `agentbox upgrade --all`，把已有 workspace 换到新镜像。
* 版本按镜像的 epoch/revision label 判断，与 tag 名无关；自建镜像缺少这些 label 时视为 unversioned，没有对应的环境 manifest，升级行为见 [使用](usage.md#升级)。

## 会话列表

环境变量、CLI 配置投影键和宿主命令从内置默认值开始。普通条目追加，`!` 开头的条目拒绝。在全局 `config.toml` 中可写：

```toml
[session]
env = ["GITHUB_TOKEN", "HF_*"]

[session.claude_settings]
keys = ["!theme", "outputStyle"]
```

用 `agentbox grant edit .` 为当前 workspace 加一层配置。例如，下次 exec 忽略 `HF_` 前缀的变量，并让 `claude mcp` 在容器内执行：

```toml
[session]
env = ["!HF_*"]

[routing.host_commands]
claude = ["!mcp"]
```

两层的拒绝都优先于追加。变量名可以精确匹配，或在非空前缀后加 `*`。投影键和宿主命令只做精确匹配，`!tui` 不影响 `tui.status_line`。四个投影段是 `[session.claude_settings]`、`[session.codex_config]`、`[session.grok_config]` 和 `[session.agy_settings]`。宿主命令按 `claude`、`codex`、`grok` 和 `agy` 分列。这些改动下次 exec 生效。

默认转发所有 CLI 的内置规则并集。系统变量（如 `PATH`）、CLI 专用控制变量和投影保留键禁止追加。拒绝的变量不会转发，也不会参与代理探测或凭据网关处理。用户额外放行的变量绕过凭据网关的扣留，按原值转发，代理变量仍受 workspace 网络规则约束。

`agentbox config check` 校验全局列表，并提示重复的内置项、同层追加又拒绝的条目、以及未匹配的拒绝项。`agentbox doctor` 显示全局生效值及来源，并列出各 workspace 的差异。旧的 `[session.env_passthrough]` 已移除。删除该段，只在 `[session] env` 中保留你需要的追加项和拒绝项。

## 会话附属文件

Agentbox 每次 managed exec 都会复制宿主的 `~/.config/ccstatusline/settings.json`。
`agy` 会话还会复制 `~/.agy-powerline/statusline.js` 与 `statusline.config.json`。这些内置项保留相对于 HOME 的路径，宿主文件缺失时跳过，已投递的副本在对应的下一次会话中删除。

用 `[[session.files]]` 追加自己的文件：

```toml
[[session.files]]
host = "~/.config/example/settings.json"
guest = ".config/example/settings.json"
optional = true
```

`host` 使用绝对路径或 `~/` 路径，`guest` 相对于容器 HOME。`optional` 默认是 `false`。已有配置若重复声明相同的内置源和目标，`config check` 会提示该条目在内置项生效的会话中忽略；重复 agy-powerline 文件的条目在其他 CLI 会话中仍会投递。给内置目标指定其他来源会报错。`agentbox doctor` 的 Files 段显示各项状态。

宿主配置可通过相对或绝对符号链接引用 workspace 内的 dotfiles。解析进入容器可写目录后，后续链接也必须留在该目录内，最终文件必须是普通文件。OAuth 文件和 Codex `auth.json` 等文件凭据要求路径中没有符号链接。旧 run 布局请先运行 `agentbox upgrade --all` 迁移。

## 工具层

容器内的 Claude、Codex、Grok、Antigravity（`agy`）、ccstatusline、uv/uvx、gh 由统一工具层提供，不随镜像固定：

* Linux 优先硬链接当前宿主 CLI（含 `agy` ELF），跨文件系统或属主限制时本地复制。Linux 宿主与镜像架构必须一致。
* macOS 下载同版本的 Linux 产物（`agy` 按宿主 `agy --version` 从 GitHub release 下载对应架构的 glibc 压缩包并校验 SHA-256，与 `codex` 共用 `[tools.mirrors] github`）；宿主已有 uv/gh 时下载 release manifest 固定版本的 Linux 产物。
* ccstatusline 与平台无关，Linux 与 macOS 都复用宿主安装，只支持依赖已打包进 `dist/ccstatusline.js` 的版本（旧版本会提示升级宿主 ccstatusline）。
* 宿主没有的工具在容器内也没有，不下载；agent 需要时可在容器内自行安装。请求的 CLI 不可用时 managed 调用立即报错并给出恢复方式。

下载只在 macOS 上进行，stderr 显示来源主机与进度，不设时限，可按 Ctrl-C 中断（不留下不完整版本，按 shell 惯例返回 130），之后配置代理或 `[tools.mirrors]` 重试。

每次 managed 调用刷新工具与 PATH，宿主升级或移除工具无需重建容器；新版本发布后每个工具只保留当前与上一个版本。宿主有某个工具但准备失败时沿用上次的版本并警告，不影响容器启动。`--version` 始终报告宿主版本。`agentbox doctor` 逐个报告宿主来源、已发布版本、各容器最近一次刷新结果、复制退回、退回旧版本、glibc 兼容性与影子安装。`XDG_DATA_HOME`、配置与状态路径应在不同启动方式之间保持稳定。

容器内更新器目标由只读空挂载保护，请在宿主更新 CLI。交互式终端会话中，若 Codex/Grok 在容器 HOME 留下的更新检查缓存显示有更新版本，会在 stderr 提示更新宿主 CLI；不联网检查，Claude 不提示，非终端会话不提示。

### 登录 shell 的 PATH

容器 `/etc/profile` 会为登录 shell（如 `bash -lc`）重设 PATH；镜像的 `/etc/profile.d/agentbox.sh` 随后把工具层目录 `/run/agentbox/ro/tools/bin` 加回 PATH 开头，已存在时不重复。旧镜像创建的容器缺少该文件时的处理见 [GPU](gpu.md#旧容器缺少镜像文件)。

Codex 的 shell 快照保存在 HOME 的 `~/.codex/shell_snapshots/`，换容器或 reset 后仍保留：处理后请开启新会话；恢复的旧会话若仍找不到工具，删除该目录下的旧快照再开启新会话。Agentbox 不自动删除或改写快照。

### 下载镜像 `[tools.mirrors]`

可用 `[tools.mirrors]` 设置 `github`、`claude`、`npm` 三个分发镜像，值为 HTTP(S) 基础 URL，不能带凭据、查询串或片段：

```toml
[tools.mirrors]
github = "https://mirror.example/github"
npm = "https://mirror.example/npm"
```

下载只使用这些显式镜像和标准代理环境变量，不读取宿主 npm registry 或 uv index，并校验官方或 release manifest 的完整性信息。

## Antigravity CLI（`agy`）

### 认证模式

`agy` 支持两种显式互斥的认证模式，不混用、不静默回退：

* **OAuth（默认，未设置 `GEMINI_API_KEY`）**：先在宿主完成个人 Google 账号的 `agy` 登录。每次 managed 会话启动前，Agentbox 读取宿主凭证（macOS 经 Keychain、Linux 经 Secret Service `secret-tool`，不可用或条目不存在时回落到 `~/.gemini/antigravity-cli/antigravity-oauth-token`），以会话期临时文件投递进容器，并在会话结束后尽力删除，不回传宿主。
  * **Unified 登录**：宿主 `agy` 1.5.30 起若存在 `~/.gemini/antigravity-cli/antigravity-oauth-token-unified-session`（且宿主未设置 `AGY_UNIFIED_LOGIN=false`），Agentbox 改读 unified 凭证（Keychain / Secret Service 账户 `antigravity-unified`，文件回落 `antigravity-oauth-token-unified`），并在容器内放置同名凭证与会话标记，容器内 `agy` 需为 1.5.30 或更高版本。两种登录方式之间不互相回退。`agentbox doctor` 显示检测到的登录方式。
  * **账号限制**：仅支持 refresh token 不轮换的**个人账号**（`consumer`）。**不支持**企业账号 / Workforce Identity Federation、Application Default Credentials（`AGY_ADC_AUTH`）、企业模型网关（`AGY_LLM_GATEWAY_*`）或会轮换 refresh token 的账号。
  * Linux 宿主如使用 Secret Service 存储凭证，需要安装 `secret-tool`（libsecret 工具）且会话总线可用，否则改用文件存储。
* **API Key**：生效的会话环境包含非空 `GEMINI_API_KEY`（及可选 `GOOGLE_GEMINI_BASE_URL`；`agy` 不接受 `GOOGLE_API_KEY`）时走 API Key 模式，不读取宿主 OAuth 凭证，并在启动前清理容器内残留的 OAuth 文件（同一容器仍有 OAuth 模式的 `agy` 会话在运行时保留）。

`agy` 暂不接入 `[proxy.gateway]` 凭据网关（OAuth 与 API Key 模式均不接入）。网关开启时 `GEMINI_API_KEY` 不会转发进 `network = "proxy"` 的容器，此时 API Key 模式以退出码 95 失败；请用 `env = ["!GEMINI_API_KEY"]` 或取消环境变量后改用宿主 OAuth 登录，或关闭网关。

### 配置投影、路由与审批

* **配置投影 `[session.agy_settings]`**：从宿主 `~/.gemini/antigravity-cli/settings.json` 按白名单投影顶层键，默认 `keys = ["model", "statusLine"]`。`modelProvider`、`toolPermission`、`permissions`、`sandbox`、`hooks`、`mcp`、`plugins` 等保留键不可列入白名单。调用者自带 `--settings` 时 Agentbox 整份让位（不写入宿主投影、审批默认与 `api-key` 模式的 `modelProvider`），并记录提示 `agy-settings-skipped`。
* **agy-powerline**：在宿主用安装器安装到默认位置 `~/.agy-powerline/`。宿主 `statusLine.command` 指向该脚本，或指向 agy-powerline 3.x 在 macOS 与 Linux 上写入的启动脚本 `statusline.sh` 时，Agentbox 改用容器 PATH 上的 Node 运行 `statusline.js`，命令后的渲染参数（如 `--theme`）保留。下次 `agy` exec 会同步宿主配置，容器中的编辑、缓存和日志留在容器内。自定义 `AGY_POWERLINE_HOME` 安装路径不受支持。无法投递脚本或首词引用其他宿主路径时，Agentbox 丢弃该设置并记录 `statusline-dropped`。调用者自带 `--settings` 时仍照常复制文件。
* **宿主白名单 `routing.host_commands.agy`**：默认在宿主直接执行 `update`、`install`、`changelog`、`help`、`--help`、`-h`、`--version`。
* **审批默认**：在 workspace 文件（`agentbox grant edit .`）所有表之前设置顶层 `permission`：
  * `permission = "full"`（默认）：写入 `toolPermission = "always-proceed"`；
  * `permission = "ask"`：不写审批键。
  * 原生 `--mode`、`--dangerously-skip-permissions` 等 flag 可在单次调用中覆盖上述默认。
* 容器内固定禁用 `agy` 自更新，请在宿主更新 `agy`。`agy acp` 照常在容器内运行；`remote-control`、`mic-serve`、`--remote-control`、`--remote-agent` 在容器内不可用，命中时记提示 `agy-arg-unsupported`。

## statusline 显示 hostname

managed 容器的 hostname 是 `managed-<project>`（非 default profile 时为 `managed-<project>-<profile>`）。grant 设置了 `hostname`（见[机器绑定的 license](#机器绑定的-licensemac-地址与-hostname)）时改用该值，statusline 也显示该值。在 statusline 里加一个显示 hostname 的部件，宿主会话显示真实主机名，managed 会话显示 `managed-<project>`，两边用同一份配置。此前创建的容器在 `list`、`status --details`、`doctor` 中标 `stale-hostname`，随下一次必要的换容器生效，不单独触发换容器。

* **Claude（ccstatusline）**：在 ccstatusline TUI 中添加 Custom Command 部件，命令填 `hostname`；或在宿主 `~/.config/ccstatusline/settings.json` 的部件列表中加入 `{ "id": "9", "type": "custom-command", "commandPath": "hostname", "color": "red" }`（`id` 取未占用的值）。下次 exec 时自动复制进容器。
* **Agy（agy-powerline）**：在宿主 agy-powerline 配置中添加 `exec` 部件，命令填 `hostname -s`。下一次 managed `agy` 会话将使用该配置。
* **Codex**：宿主 `~/.codex/config.toml` 的 `[tui]` 下，在 `status_line` 中加入内置条目 `"hostname"`，例如 `status_line = ["hostname", "model-with-reasoning", "context-used"]`。
* **Grok**：宿主 `~/.grok/config.toml` 中设置命令型 status line。命令型可能替换 builtin 部件，加入前请确认：

  ```toml
  [ui.status_line]
  type = "command"
  command = "hostname"
  ```

## 机器绑定的 license：MAC 地址与 hostname

按机器绑定的 license（FlexLM 一类，检查 MAC 地址和/或 hostname）可以在 workspace 容器内使用。在 workspace grant（`agentbox grant edit .`）所有表之前设置顶层键：

```toml
workspace = "/absolute/project"
mac_address = "02:00:00:00:00:01"
hostname = "lic-host"
```

* `mac_address`：6 组两位十六进制，`:` 或 `-` 分隔，大小写不限，统一为小写 `:` 形式。须为单播地址（首字节最低位为 0）且不能全零；可以是网卡的真实（全局）地址。作用于容器唯一的网络：默认的 Docker bridge，或 `network = "proxy"` 时的 `agentbox-proxy`。不设置时 Docker 每次重启容器都会换一个随机 MAC，license 无法绑定。
* `hostname`：RFC 1123 主机名，可含 `.`（FQDN），每段最长 63 字节，总长最长 64 字节，统一为小写。设置后替换 `managed-<project>`。
* 两个键在 `grant apply`、`upgrade`、`reset` 换容器后保持不变。
* **首次创建容器前同时设好两者**。之后修改：
  * `mac_address` 修改、删除后运行 `agentbox grant apply`，原地断开并重连容器网络，不换容器，可写层与 `/tmp` 保留。运行中的容器会短暂断网，IP 可能变化，确认提示中会说明；已停止的容器不询问。删除该键后由 Docker 重新分配地址。原地切换需要 Docker 守护进程 API 1.54 或更高（本机 Docker 29.8 实测：以低于 1.54 的版本请求时守护进程返回成功但忽略 MAC），并且 Docker endpoint 是本地 unix socket；否则 `grant apply` 改为换容器完成，并在确认中说明。
  * `hostname` 修改、删除须换容器：Docker 不能修改已有容器的 hostname。`agentbox grant apply` 保存可写层后换容器。
* 同一宿主上各 workspace 的 MAC 不得重复：同一网络上重复的 MAC 会让两个容器都断网。创建容器和 `grant apply` 时与其他 managed 容器的实际 MAC 以及其他 workspace grant 中声明的值比较，冲突即拒绝；`agentbox doctor` 报告 grant 文件之间的重复。
* 容器的实际 MAC 与 `mac_address` 不符，或容器没有连上网络时，`list` 标 `stale-mac` 或 `network-detached`，`status` 与会话给出一行提示，运行 `agentbox grant apply` 修复，不阻断会话。未设置 `mac_address` 时不检查。
* 其他机器标识不在支持范围内：DMI / `product_uuid`、磁盘序列号、USB dongle 无法设置；`/etc/machine-id` 可在容器内自行修改，随可写层保留。
* Agentbox 不检查 license 是否合规。把同一个 MAC 复制到多台机器使用是否符合 license 条款由用户负责。

## workspace 网络代理

可让指定 workspace 的全部流量经 mihomo sidecar（TUN）走代理，支持黑白名单与 API 凭据网关。

**平台**：Linux rootful Docker Engine，包括能从宿主进程访问 Windows loopback 代理的 WSL2 mirrored。Docker Desktop / OrbStack 与 rootless Docker 不支持，代理启动会被拒绝；普通 workspace 不受影响。

### 启用

1. 在全局配置（`agentbox config edit`）中添加 `[proxy]`，例如：

   ```toml
   [proxy]
   mode = "host"
   subnet = "198.51.100.0/24"
   egress_subnet = "203.0.113.0/24"
   final = "proxy"                   # proxy | direct | reject
   reject = ["full:blocked.example"]
   direct = ["example.org", "192.168.50.0/24"]
   proxy = ["keyword:api"]

   [proxy.host]
   upstream = "socks5://127.0.0.1:7890" # http 或 socks5，须写明端口
   relay_port = 17890

   [proxy.gateway]
   enable = true                     # 默认 false
   port = 18080
   ```

2. 在 workspace grant（`agentbox grant edit .`）的所有 TOML 表之前加入 `network = "proxy"`。省略或写 `"default"` 使用 Docker 默认网络。
3. 运行：

   ```sh
   agentbox config check
   agentbox grant apply .
   agentbox proxy status
   ```

切换网络模式需要换容器（保留可写层），不能原地修改已有容器。只有启用了代理的 workspace 才要求 `[proxy]` 存在；配置有误只影响代理 workspace。

### 规则与上游

* 规则顺序：reject、direct、proxy，然后是 standalone 模式下的原生 rules，最后是 `final`。
* 写法：裸域名匹配该域名及子域名，`full:` 精确匹配域名，`keyword:` 匹配关键字，IPv4/CIDR 按地址匹配（不解析域名）。规范化后重复的条目报错。
* `subnet` 与 `egress_subnet` 必须是规范的 IPv4 网段，前缀不长于 /24，互不重叠，避开 10/8、loopback、fake-IP 与 multicast 范围。已部署的网络不支持修改 subnet。
* host 模式下 loopback 上游经宿主 keeper 中转（loopback SOCKS5 中转不提供 UDP）；非 loopback 上游由 sidecar 直接连接。
* standalone 模式复用宿主的 mihomo YAML：

  ```toml
  [proxy]
  mode = "standalone"
  [proxy.standalone]
  config = "~/.config/agentbox/mihomo.yaml"
  target = "my-proxy-group"
  ```

  `target` 必须是 YAML 中的节点或组名。节点、provider、组、DNS 上游和原生 rules 可复用；监听器、tun、dns 监听、routing-mark 等由 Agentbox 管理的键不能设置，`config check` 一次列出全部冲突键并退出 95。原生 `MATCH` 与显式 `final` 冲突；没有 `MATCH` 时自动补上 `final`。

代理镜像（mihomo）独立于 managed 镜像，版本由 Agentbox 内置，由 `agentbox pull`、`agentbox upgrade` 一并拉取，代理 workspace 启动时缺失也会自动拉取。`[proxy]` 中的 `image`（及可选 `digest`）是高级选项，仅用于指向同一版本的镜像站或私有仓库副本，设置后 doctor 会警告。URL 中的用户名密码只保存在宿主的私有配置中，`config show` 脱敏。

### 生效与停止

* 修改配置不影响正在运行的代理，只把代理标为 `stale-proxy`；运行 `agentbox config apply` 应用（重启组件，进行中的连接和网关 token 失效），或等组件停止后再启动时应用。应用失败时代理 workspace 拒绝新会话，重试 `config apply`。
* 最后一个代理 workspace 停止约 30 秒后 sidecar 自动停止，下一次会话自动恢复。sidecar 停止时代理 workspace 断网，不会降级为直连。
* `agentbox proxy stop` 停止组件；仍有代理 workspace 运行时须加 `--force`。
* 代理 workspace 不转发任何 `*_proxy` 环境变量（含 `NO_PROXY`），避免与 TUN 叠加。

### API 凭据网关

`[proxy.gateway] enable = true` 时，代理 workspace 中 Claude 的 `ANTHROPIC_API_KEY` / `ANTHROPIC_AUTH_TOKEN`、Codex 配置中的 key、Grok 的 `XAI_API_KEY` 在宿主解析，每次会话换成一次性 token，容器只得到 token 与网关地址 `http://gw.agentbox:8080`，真实凭据不进入容器。会话结束后 token 失效。

网关开启时，其他名字以 `_KEY`、`_TOKEN`、`_SECRET` 结尾而网关不替换的透传变量（如 `CODEX_API_KEY`、`CLAUDE_CODE_OAUTH_TOKEN`）不转发，提示 `gateway-withheld`。Bedrock/Vertex 保持原路径并提示 bypass；`ANTHROPIC_CUSTOM_HEADERS` 等自定义 header 仍照常透传，可能含凭据。网关不限制模型或额度，日志不记录 key、请求体或 URL。

### 状态与诊断

| 命令 | 作用 |
|---|---|
| `agentbox proxy status` | 配置、平台、网络、sidecar、keeper、ws 路由与 stale 状态 |
| `agentbox config check` | 有 `[proxy]` 时渲染配置、运行 `mihomo -t`、探测宿主 loopback 上游 |
| `agentbox logs --proxy [-f]` | sidecar 与 keeper 日志 |

`list`、`status`、`doctor` 显示 `network: proxy`、`proxy-down`、`route-missing`、`stale-proxy`。代理配置错误退出 95，代理准备失败退出 92。卸载使用过代理的安装时的注意事项见 [全新安装迁移](migration/fresh-install.md#workspace-代理的清理)。

## 默认网络的宿主 loopback 代理

在宿主设置 `HTTP_PROXY`、`HTTPS_PROXY` 或 `ALL_PROXY`（及小写形式），例如
`http://127.0.0.1:7890`，受管会话与 `agentbox exec` 会经 stdio 隧道访问宿主代理。
代理只需监听 loopback，无需开启 LAN 或添加防火墙规则，无新增 grant/config 开关。
需要包含 helper 协议 9 的环境；旧镜像请执行 `agentbox upgrade`。

端口通常保持原值；冲突时显示 `proxy-forward-port` 并改写本次会话变量。
每容器最多登记 8 个目标，超过时执行 `agentbox stop` 后重试。会话退出后后台
进程仍可使用已经登记的代理，容器停止后登记清空。无代理变量的会话不自动注入。
NO_PROXY 按白名单转发；SOCKS 仅支持 TCP。程序不读取代理变量时仍可直连。
`network = "proxy"` 不转发这些变量，继续使用它自己的强制代理配置。

## remote 访问

`[[remote]]` 让容器内的 agent 用原生 OpenSSH（`ssh`、`scp`、`sftp`、`rsync`、`git`、`-L`/`-R`）访问 grant 授权的目标：

* 本机或另一台主机上的 agentbox workspace；
* 本机或另一台主机上的任意 Docker 容器，不必是 agentbox workspace；
* 主机 shell：另一台主机，或 `host = "localhost"` 时经本机 sshd 登录的本机。

容器只发送条目名字，目标、ssh 参数和认证信息都由宿主按 grant 生成；宿主的 SSH 身份与密码不进入容器。本机目标不经过 ssh，由本机 agentbox 直接以 `docker exec` 进入；远端目标经宿主 ssh 到达对方，对方的 agentbox 以同样方式进入（远端主机 shell 只需对方的 sshd）。

### 配置

在 workspace grant 中添加（`agentbox grant edit .`），每个目标一个条目：

```toml
[[remote]]
name   = "gpu"                 # 容器内 ssh gpu
host   = "gpu-host"            # ~/.ssh/config 的 Host 名或主机名
target = "~/src/train"         # 远端 workspace 路径

[[remote]]
name   = "db"
target = "pg-dev"              # 本机容器 pg-dev（省略 host 表示本机）
user   = "postgres"

[[remote]]
name     = "lab"
host     = "alice@10.0.0.5:2222"
password = "..."               # 明文，见下文风险说明

[[remote]]
name     = "lab-ci"
host     = "alice@10.0.0.5:2222"
target   = "ci-runner"         # 远端容器
password = "..."               # 同一 host 的条目认证须一致
```

| 键 | 说明 |
|---|---|
| `name` | 必填。容器内 `ssh <name>` 使用的名字：1–63 个 `a-z`、`0-9`、`.`、`-`，以字母或数字开头；同一 grant 内不可重复 |
| `host` | 可选，省略表示本机。可写 `~/.ssh/config` 中的 Host 名或主机名，原样交给 ssh；也可写 `user@host`、`host:port`、`user@host:port`、`[v6]:port` 或裸 IPv6 地址，由 agentbox 拆成 `-l`、`-p` 传给 ssh（OpenSSH 本身不解析 `user@host:port`）。不得以 `-` 开头，不得含空白、控制字符或非 ASCII 字符。访问本机 shell 写 `host = "localhost"`，此时经本机 sshd 登录 |
| `target` | 可选。workspace 路径、workspace ID、容器名或容器 ID，解析顺序见下文。有 `host` 时省略表示该主机的 shell；`host` 与 `target` 不能都省略 |
| `user` | 可选，只用于非 workspace 容器，作为 `docker exec -u`，格式 `user[:group]`（名字或数字），默认取容器配置的 `USER`。workspace 目标写 `user` 会被拒绝；主机 shell 的登录用户写在 `host` 中（`user@host`） |
| `password` | 可选，明文密码，须与 `host` 一起使用，与 `identity` 互斥。不得含换行或 NUL |
| `identity` | 可选，私钥路径（绝对路径或 `~/` 开头），须与 `host` 一起使用。以 `-i <key> -o IdentitiesOnly=yes` 免交互登录；`grant check` 检查文件存在、是普通文件且其他用户不可访问 |
| `agentbox` | 可选，只用于远端 workspace 或远端容器（`host` 与 `target` 都有）：远端 agentbox 的绝对路径或 `~/` 路径。默认依次查找远端非登录 `PATH`、`~/.local/bin/agentbox`、登录与交互 shell 的 `PATH` |

`target` 在目标所在主机上按以下顺序解析：

1. 以 `/` 或 `~/` 开头：workspace 路径，须是该主机上已 `manage` 的 workspace；
2. 与 `agentbox list` 显示的 workspace ID（12 位十六进制）或完整 ID 相同：该 workspace；
3. 否则作为 Docker 容器名或容器 ID；容器 ID 至少写 12 位。带 agentbox workspace 标签的容器按其 workspace 处理；
4. 都找不到时报错。名字形如 workspace 容器名但容器尚未创建时，提示改写为 workspace 路径。

其他约定：

* `target`、`user`、`identity`、`agentbox` 只接受字母、数字与少量符号，会在远端 shell 中加引号使用。
* 同一 `host`（含用户与端口，主机名不区分大小写）的多个条目须使用相同的 `password` 或 `identity`。
* `[[remote]]` 每次打开连接时重新读取，修改后无需 `grant apply`，也不换容器。
* 容器内 `/etc/ssh/ssh_config.d/agentbox.conf` 列出已授权的名字，可直接 `ssh gpu`、`scp f gpu:`、`rsync -a dir gpu:`。会话开始、`agentbox exec` 与 `grant apply` 时刷新；容器内 `~/.ssh/config` 中的同名设置优先。
* workspace 目标的命令与 sftp 从 workspace 根目录开始。workspace 容器停止时自动启动；需要 `upgrade`、迁移或正在维护时拒绝，并提示应由谁处理。非 workspace 容器未运行时报错，不会自动启动。
* `grant show` 把密码显示为 `<hidden>`；密码不写入命令行、环境变量、日志和 `remote check` 输出。
* 含 `[[remote]]` 的 workspace 在容器运行期间常驻一个宿主 reaper 与隧道进程。

### 认证与 host key

有 `host` 的条目由 agentbox 自动建立并复用到该主机的 ssh 主连接（ControlMaster），每个 host 与认证方式一条，空闲 10 分钟后关闭；远端断开后下次使用时自动重建。认证方式：

* 不写 `password` 与 `identity`：使用宿主 `~/.ssh/config`、默认密钥与 ssh-agent，以 `BatchMode=yes` 运行，不会提示。须能在宿主以 `ssh <host> true` 免交互登录。
* `identity`：只用该私钥。带口令的私钥无法使用，`remote check` 会指出。
* `password`：宿主 OpenSSH 须为 8.4 或更新。agentbox 只应答一次密码提示（`password` 或 PAM `keyboard-interactive` 的密码提示），不自动重试；验证码、私钥口令等其他提示一律拒绝，连接立即失败。密码以明文存放在 grant 文件中，任何能读取该文件的进程都能取得它；能用密钥时优先用密钥。

需要验证码、硬件密钥确认等交互认证的主机无法直接配置。可在宿主 `~/.ssh/config` 中为它写一个带免交互密钥的 Host 别名，在 `host` 中引用该别名。跳板机（`ProxyJump`）、端口、加密算法等复杂设置同样写进 `~/.ssh/config`，grant 不重复这些项。

host key 由 agentbox 自己的 known_hosts 管理，位于 `~/.local/state/agentbox/ssh/known_hosts`（设置了 `XDG_STATE_HOME` 时在 `$XDG_STATE_HOME/agentbox/ssh/known_hosts`），不读写 `~/.ssh/known_hosts` 与系统 known_hosts：

* 首次连接自动接受并记录对方的 host key，不提示，也不与 `~/.ssh/known_hosts` 比对。对首次连接的网络路径有疑虑时，先核对再启用条目。
* 之后 key 变化时连接失败，提示中给出删除旧条目的命令（`ssh-keygen -R '<host>' -f <known_hosts>`）。先确认新 key 可信，再删除并重试。
* 该文件不可写时只警告，不记录 host key。

### 能力差异

| 能力 | workspace | 其他容器 | 远端主机 shell |
|---|---|---|---|
| 命令、交互 shell、PTY | 支持 | 支持，须有 `/bin/sh`；shell 取 `/etc/passwd` 中的登录 shell，缺省 `/bin/sh` | 支持；容器内 ssh 设置的环境变量不传递 |
| sftp、默认 `scp` | 内置 sftp | 容器内有 `sftp-server` 时可用，否则报错；可改用 `rsync`、`tar`、`cat` 经命令传输 | 远端 sshd 的 sftp 子系统 |
| `-L`/`-R` | 在 workspace 内中继 | `--network host` 时宿主直接拨号或监听；否则按需启动中继；`-L` 到容器回环地址且该端口已发布到宿主时，直接连宿主端口 | 经主连接（`-W`、`-O forward`） |
| 断开 | SIGHUP，约 2 秒后仍存活的进程视为有意脱离（如 `setsid -f cmd`），保留运行并报告 PID 与命令行 | SIGHUP，约 2 秒后 SIGKILL 同一会话的进程；不报告脱离进程，用 `setsid` 主动脱离的进程不会被清理 | 按 OpenSSH 客户端断开处理，没有 PTY 的远端命令可能继续运行 |
| 被信号杀死的退出码 | 128+N | 128+N | 255，与连接错误无法区分 |

agent 转发（`-A`）与 X11 转发不支持。

### 端口转发与 helper

* 中继在第一次 `-L`/`-R` 请求时才启动，没有转发连接和监听约 20–30 秒后退出，下次请求时再启动。
* 其他容器：Linux rootless Docker 上，宿主有 `nsenter` 时由宿主 agentbox 进入目标的网络命名空间；其余情况（rootful Docker、Docker Desktop、OrbStack，或 nsenter 不可用）启动一个与目标共享网络的 helper 容器（`docker run --rm --network container:<目标>`，标签 `agentbox.relay`），镜像为当前配置的 base 镜像。首次使用可能需要拉取镜像或等待容器创建，较慢。
* `-R` 的通配地址（省略、`*`、`0.0.0.0`、`::`、`localhost`）只监听 `127.0.0.1`，与 OpenSSH `GatewayPorts=no` 相同。
* 目标重启后旧中继失效，已建立的转发连接断开，下次请求时重建。
* 连接结束时 helper 随之退出并删除。异常残留的 helper 由含 `[[remote]]` 的运行中容器的宿主 reaper 定期清理，`agentbox doctor` 报告无主 helper 并给出 `docker rm -f` 命令。
* 无法启动中继时，转发请求被拒绝（`port forwarding is not available for this target`），命令与 shell 不受影响。

### 前提与版本

* 本机容器（发起 `ssh <name>` 的一侧）需要 helper 协议 9 或更新；workspace 目标需要 helper 协议 10。旧容器执行 `agentbox upgrade`。
* 远端 workspace 与远端容器需要对方安装同一版本的 agentbox，`remote check` 在版本不同时警告。远端主机 shell 不需要对方安装 agentbox。
* 远端 ssh-proxy 由 sshd 以非登录 shell 启动，启动时会读取远端登录 shell（`$SHELL -lc`，5 秒超时）的 `PATH`，排在 sshd 给出的 `PATH` 之前。查找宿主 uv 等工具时，看到的目录与远端终端会话一致。只写在交互 shell 配置里的目录（如 `~/.bashrc` 中非交互即返回的判断之后）不会被读到，应改写到 `~/.profile` 等登录配置中。

### 命令

| 命令 | 作用 |
|---|---|
| `agentbox remote check [-v] [--path P] NAME...\|--all` | 检查当前（或 `--path` 指定的）workspace 中指定或全部条目 |
| `agentbox remote check [-v] --all-workspaces` | 检查所有 managed workspace 的全部条目 |
| `agentbox remote sessions` | 列出本机的出站、入站会话与 ssh 主连接 |
| `agentbox remote disconnect NAME\|ID\|--all` | 断开会话，列出 workspace 目标中被保留的脱离进程 |
| `agentbox remote disconnect --id ID` | 断开 ID 完全匹配的会话 |

`remote check` 每行一个条目，列出 workspace、名字、通路、结果（`ok`、`warn`、`FAIL`）、能力（shell、sftp、转发方式）和说明，`-v` 显示详细信息。它会建立 ssh 主连接并在目标主机上检查目标，但不唤醒 workspace、不启动容器。同一主机与认证只认证一次，最多 4 个条目并行。有条目失败时退出码为 1，只有警告时为 0。

### 安全提示

* 目标为 `--privileged`、共享宿主 PID 或网络命名空间、挂载 `docker.sock` 或宿主目录的容器，以及主机 shell，相当于给 agent 宿主级权限。`remote check` 对这些情况给出警告（`warn`），连接不受阻止。
* remote 流量经宿主 ssh 或 `docker exec` 发出，不经过 `network = "proxy"` 的规则；`doctor` 对这类 workspace 给出提示。
* agent 进入 workspace 后拥有该 workspace 的全部 grant；workspace 中可写的文件可能被该主机上的 CLI 执行，与本地相同。
* grant 文件位于 `~/.config/agentbox/workspaces/`。workspace 根目录或 grant 挂载覆盖该目录时，容器能读到其中所有 grant，包括 `password`；`doctor` 对此给出警告。
