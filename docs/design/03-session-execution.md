# 会话执行:docker exec、取消与错误

## 1. 调用形态

managed 调用等价于:

```text
docker exec
  -i
  [-t]                          仅交互终端模式,见下
  -w <cwd>
  -e AGENTBOX_EXEC_ID=<exec-id>
  -e <env-name>                 值仅存在于 docker client 的 environment
  <container>
  /usr/local/bin/agentbox-exec -- <real cli absolute path> <original args...>
```

* TTY 按调用方 stdio 决定,见 1.1;
* stdin/stdout/stderr 字节级透传,docker CLI 负责 stdout/stderr demux(TTY 模式下 stderr 并入 stdout,由 docker 决定);
* Agentbox 不解析 Claude stream-json、Codex app-server JSON-RPC、tool calls、slash commands 等任何协议内容;
* `-w` 用实际 cwd,不是 workspace root。

### 1.1 TTY 分配

两类调用方对 TTY 的要求相反,由 shim 自身 stdio 区分,不做来源推断:

| 模式 | 判定 | `docker exec` | 理由 |
|---|---|---|---|
| 管道模式 | 其余一切情况 | `-i` | AionCore 全程 piped stdio(会话)或 stdin=null(探测),TTY 会引入 ANSI 与行编辑,破坏 NDJSON 协议 |
| 交互终端模式 | stdin **且** stdout 均为终端 | `-i -t` | 用户在终端直接运行 CLI(`00` 第 1 节)。无 TTY 时容器内 CLI 看到的 stdin 是管道,会进入非交互模式,例如 claude 隐式 `--print`,3 秒无输入后报错退出 |

约束:

* 判定使用真正的 isatty(`ioctl`),不得用 `ModeCharDevice`:`/dev/null` 也是字符设备,会被误判并导致 docker 报 "the input device is not a TTY";
* AionCore 永远不满足判定条件,管道模式的 docker argv 与 stdio 接法与引入本节之前完全一致;交互终端模式与管道模式只有三处差异:`-t`、docker client 直接持有终端作为 stdout(见下)、第 4 节 wrapper 的前台进程组。不得在两种模式间引入其他分支;
* 交互终端模式下 shim 必须把自身 stdout 的文件描述符原样交给 docker client,不得经管道采样。docker client 从自己的 stdout 读取终端尺寸并在 SIGWINCH 时同步给容器;stdout 为管道时容器内伪终端尺寸为 `0 0`,CLI 退回 80×24 且不随窗口变化(2026-09 实测);
* 代价:该模式下 runtime 的 exec 失败(`-w` 不存在、可执行文件不存在)在 `-t` 下只出现在 stdout(实测,退出码 127),因而无法按第 3 节归类为 provisioning 错误,只能原样显示并转发退出码;daemon 错误(`Error response from daemon`)仍在 stderr,照常采样归类。exec 前的 running 检查与 host/container 路径一致使这类失败罕见,不为此增加预检;
* stdin 为终端、stdout 为管道(如 `claude -p "..." | jq`)按管道模式处理,行为等同宿主 CLI 的 stdin 不可用;
* 交互终端模式下宿主终端由 docker client 置为 raw,Ctrl-C 以字节进入容器伪终端,由 CLI 自行处理,shim 不会收到 SIGINT;关闭终端产生的 SIGHUP 仍走第 4 节反向 kill 快速路径;
* 窗口尺寸变化由 docker client 转发,Agentbox 不参与。

## 2. 环境变量转发

`docker exec` 不继承调用方环境,必须逐个 `-e` 转发。AionCore 通过环境向 CLI 注入 API key、`ANTHROPIC_*`、`NO_COLOR`、`TERM` 等,漏传会直接改变 CLI 行为。

默认白名单:

```toml
[session.env_passthrough]
keys = ["ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL",
        "GEMINI_API_KEY", "GOOGLE_GEMINI_BASE_URL",
        "NO_COLOR", "TERM", "LANG", "LC_ALL", "http_proxy", "https_proxy", "no_proxy",
        "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "all_proxy"]
prefixes = ["ANTHROPIC_", "AIONUI_", "CLAUDE_", "CODEX_", "GROK_", "XAI_", "AGY_CLI_"]
```

Grok 的 key 与 endpoint(`XAI_API_KEY`、`GROK_XAI_API_BASE_URL` 等)与 Claude 的 `ANTHROPIC_*` 一样经前缀转发(`02` 第 8.5 节)。Agy 的 API key 与可选端点(`GEMINI_API_KEY`、`GOOGLE_GEMINI_BASE_URL`)经显式 `keys` 转发,界面类开关经 `AGY_CLI_` 前缀转发(`02` 第 8.7 节),不放行 `GOOGLE_` 或 `AGY_` 前缀。

环境变量只是三类透传项目之一,CLI 配置键与附属配置文件见 `02` 第 8 节。

不转发(`envNever` / `envNeverPrefixes`):`PATH`、`HOME`、`USER`、`LOGNAME`、`NODE_OPTIONS`、`SHELL`、前缀 `AGENTBOX_` / `ANTIGRAVITY_` / `AGY_LLM_GATEWAY_`、其他未列出的变量。`HOME`、`USER` 在容器 create 时已固化,不可由会话环境覆盖。转发的值不进日志。

`CODEX_HOME`、`CODEX_API_KEY`、`CODEX_ACCESS_TOKEN` 即使被 `CODEX_` 前缀命中也必须拒绝转发;`CLAUDE_CONFIG_DIR` 即使被 `CLAUDE_` 前缀命中也必须拒绝转发;`GROK_HOME`、`GROK_CONFIG`、`GROK_CONFIG_PATH`、`GROK_AUTH_PROVIDER_COMMAND`、`GROK_LOG_FILE` 即使被 `GROK_` 前缀命中也必须拒绝转发;`AGY_CLI_FORCE_FILE_TOKEN_STORAGE`、`AGY_CLI_DISABLE_AUTO_UPDATE`、`AGY_ACCOUNT`、`AGY_ADC_AUTH`、`GOOGLE_APPLICATION_CREDENTIALS`、`GOOGLE_GENAI_USE_VERTEXAI`,以及前缀 `ANTIGRAVITY_`(宿主路径与控制通道)和 `AGY_LLM_GATEWAY_`(企业模型网关)即使被前缀或手工白名单命中也必须拒绝转发。其中 `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1` 与 `AGY_CLI_DISABLE_AUTO_UPDATE=true` 由 Agentbox 在 `agy` 会话中固定注入,不转发调用者值。`CODEX_HOME`、`CLAUDE_CONFIG_DIR` 与 `GROK_HOME` / `GROK_CONFIG_PATH` / `GROK_LOG_FILE` / `GROK_AUTH_PROVIDER_COMMAND` 会把宿主路径或宿主命令错误带入 Linux 容器(宿主 Claude settings 由 `02` 第 8.3 节投影,宿主 Grok config 由 `02` 第 8.5 节投影,不靠这些变量);`GROK_CONFIG` 是调用者 overlay,managed 会话不支持;`CODEX_API_KEY` / `CODEX_ACCESS_TOKEN` 会绕过单一凭据桥。`AGENTBOX_CODEX_BASE_URL` 与 `AGENTBOX_CODEX_API_KEY` 是 Codex 配置桥的可选输入(`02` 第 8.1 节凭据来源),由 shim 消费,不作为普通 passthrough 变量进入容器。

代理 workspace 不转发任何 `*_proxy` 变量(大小写不敏感,包括 NO_PROXY)。active gateway 开启时,已知 API key 与 endpoint 经宿主登记替换为会话 token/网关地址,`gatewayEnv` 只记录被替换的名字。详见 [06](06-network-proxy.md)。

### 2.1 值不进 Docker argv

禁止构造 `docker exec -e NAME=value`。Docker argv 可被同一宿主上的进程列表观察,这会暴露 API key、AionUI runtime/bridge token 及其他白名单值。

正确实现是:

1. 对白名单做完整过滤后,用按名字覆盖的方式构造 `docker` 客户端进程的 `Cmd.Env`;
2. Docker argv 仅追加 `-e NAME`,不携带值;
3. Codex 配置桥解析出的 `AGENTBOX_CODEX_API_KEY` 也遵循同一路径,但它不来自调用者白名单:值由凭据来源解析决定(`02` 第 8.1 节),按名覆盖写入 `Cmd.Env`;
4. 必填值在执行 Docker 前检查;对未设置的可选变量不生成 `-e NAME`;
5. 日志不记录 `Cmd.Env` 或任何环境变量值。

2026-09 在 OrbStack/Docker CLI 上实测:

* 客户端 environment 存在 `NAME=value` 时,`docker exec -e NAME` 会将值正确注入容器;
* 客户端 environment 不存在 `NAME` 时,容器内该变量不存在,而不是空字符串;
* 宿主进程列表只显示 `docker exec -e NAME ...`,不显示值。

### 2.2 宿主 loopback 代理转发

默认网络 workspace 的受管会话和 `agentbox exec` 将白名单中的 loopback
代理经 `docker exec -i` stdio 隧道转发。宿主 reaper 拨号宿主 loopback，
容器 helper 在 127.0.0.1 及尽力在 ::1 监听；宿主不新增网络监听。

* `localhost`、`*.localhost`、`0.0.0.0`、`::` 规范化为 127.0.0.1；
  其他 loopback IP 保持目标，不做 DNS 查询。HTTP/HTTPS 默认端口为 80/443，
  SOCKS4/4a/5/5h 为 1080；未知 scheme 缺省端口无法确定时原样转发。
* 优先保留宿主端口。目标冲突或端口无法绑定时分配随机端口，改写该会话的
  host:port，保留 userinfo、path、query，并给出 `proxy-forward-port` 提示。
* 每容器最多 8 个上游，监听只增不减，容器停止后清空。超过上限返回 95，
  提示 `agentbox stop` 后重试。隧道准备失败返回 92，不退回直连。
* 旧 helper（协议低于 7）继续丢弃 loopback 代理，提示 `agentbox upgrade`；
  `network = "proxy"` 仍丢弃全部代理变量，包括 NO_PROXY。
* 默认白名单包含 ALL_PROXY/all_proxy。NO_PROXY 按通常白名单规则转发。
  不读取环境代理的程序仍可直连；不支持 UDP；endpoint 变量原样转发。
* 日志 `proxyForward` 只含变量名和容器端口，不记录 URL、用户名或密码。

隧道采用独立的简单分帧，多路复用 TCP 流，每流 256 KiB 字节窗口，支持 TCP
半关闭。全部流共用一条 `docker exec` stdio，吞吐受其限制，低于宿主直连。

## 3. 退出码

* 真实 CLI 正常启动后返回 non-zero,原样转发,不篡改 stderr;
* docker client 自身失败返回 125/126/127,与 CLI 同值不可区分。处理:exec 前先 `docker inspect` 确认容器 running;exec 返回 125/126/127 且 stderr 或 stdout 开头为 docker 特征信息(`Error response from daemon`、`OCI runtime exec failed`、`exec: "..."`)时判为 provisioning 错误。交互终端模式不采样 stdout,见第 1.1 节;
* Agentbox 自身错误使用独立退出码 **90–99**,并以 `Agentbox:` 前缀输出到 stderr:

| 退出码 | 含义 |
|---|---|
| 90 | 未实现 / 用法错误 |
| 91 | 递归护栏触发 |
| 92 | provisioning 或 Docker 错误 |
| 93 | 宿主状态文件错误(`workspaces.json` 等) |
| 94 | 显式 managed 但 cwd 不在 managed workspace 内 |
| 95 | 配置错误:`config.toml`、workspace grant、宿主 Claude settings 不可读或无效,必需的附属文件缺失 |

90–99 只用于 Agentbox 自身的错误。用户在 CLI 启动前中断(如 macOS 上工具下载时按 Ctrl-C)不是错误,按 shell 惯例返回 130(128+SIGINT),与被 SIGINT 中断的命令一致。

## 4. 取消与孤儿清理

### 问题

AionCore 取消会话的方式是协议内 interrupt,超时后对 shim 的**进程组 SIGKILL**,从不发 SIGTERM/SIGINT。在 OrbStack 上实测,宿主侧 `docker exec` 客户端被 SIGKILL 或 SIGTERM 后,容器内进程既收不到信号也收不到 stdin EOF,会无限期运行。只有客户端主动正常关闭 stdin 时 EOF 才会传播。

同时,宿主 macOS 与容器 Linux 是两个内核,flock、POSIX 锁、FIFO、unix socket 都不会穿过 bind mount(已实测),容器内无法直接观察宿主进程死亡。

### 方案

由内核在进程死亡时释放的资源是 flock,观察者放在宿主侧。

**shim 侧**

1. 生成 `exec-id`,在 `~/.local/state/agentbox/run/<container>/rw/exec/<exec-id>.lock` 上持有 `LOCK_EX` flock,进程存活期间不释放;
2. 以 `docker exec` 启动 wrapper,等待其退出并转发 exit code;
3. 收到 SIGTERM/SIGINT/SIGHUP 时,先执行反向 kill(`docker exec <container> agentbox-exec --kill <exec-id>`),再退出;这是快速路径,SIGKILL 场景由 reaper 兜底。

**容器内 `agentbox-exec` wrapper**

1. 启动真实 CLI 前,若 umask 为 0(OrbStack 上 `docker exec` 的进程即如此,workspace 中新建文件在宿主会是 0666)则改为 022;其他取值(用户设置的 077、Linux 默认的 022 等)保持不变。不提供配置项,不改宿主 umask;
2. 把真实 CLI 放进独立进程组(`setpgid`),stdio 直接继承,不经手任何字节;stdin 为 wrapper 的 controlling tty(第 1.1 节交互终端模式,以 `TIOCGPGRP` 成功判定)时,还须把该进程组设为伪终端的前台进程组(`tcsetpgrp`,Go 中为 `SysProcAttr{Foreground: true, Ctty: 0}`),否则 CLI 处于后台进程组,读终端或切 raw 模式时收到 SIGTTIN/SIGTTOU 被挂起;`--kill` 仍按进程组生效,语义不变;
3. 把子进程 PID 写到 `/run/agentbox/exec/<exec-id>.pid`;
4. 等待子进程退出,以其 exit code 退出,并删除 pid 文件;
5. `--kill <exec-id>` 模式:读取 pid 文件,对进程组先 TERM,宽限 5 秒后 KILL。

**宿主侧 reaper**

reaper 同时维护 `reaper.sock`（0600）和 `proxy-forward.json`（0600），
二者位于 run 目录根，该目录本身不挂进容器；容器只见读写的 `rw/`（`/run/agentbox`）与只读的 `ro/`（`/run/agentbox/ro`，见 `02` 第 6 节），uv broker socket 位于 `rw/uv-link.sock`。整体挂载 run 目录的旧布局容器不创建 `reaper.sock`，转发以 92 拒绝并提示 `agentbox upgrade`。登记非空时保持运行，持有一条隧道 exec；断开时退避重连，
按原登记端口重建。登记为空时保留原有 5 分钟空闲退出规则。
`tunnel.log` 按 1 MiB 轮转保留一份，只记端口及错误类别。
会话结束不会撤销登记，因此后台进程继续可用。容器 create/start 前及停止后清空。
Linux `setsid` 不脱离 cgroup；systemd 停服务或 logind 清理会话可能杀死 reaper，
下一次会话或 `agentbox exec` 恢复，doctor 报告登记非空而隧道异常。

1. 每个容器一个 reaper 进程,首次创建容器或发现 reaper 不在时由 shim 启动:双重 fork 加 `setsid`,父进程变为 launchd/init,因而不在任何后续 shim 的进程组与 AionCore 的后代快照中,不会被一并清扫;
2. reaper 对 `run/<container>/reaper.lock` 持 flock 保证单例,shim 用 `LOCK_NB` 试锁判断其是否存活;
3. reaper 监视 `run/<container>/rw/exec/` 目录,对每个 `<exec-id>.lock` 在独立 goroutine 中做**阻塞式** flock。shim 死亡(正常或 SIGKILL)时内核释放锁,flock 立即返回,无需轮询;
4. 拿到锁后检查 pid 文件是否仍存在,存在则执行 `docker exec <container> agentbox-exec --kill <exec-id>`,然后清理 lock 与 pid 文件;
5. 容器停止、被删除,或 exec 目录空闲超过一段时间后 reaper 自行退出。

reaper 与容器同生命周期,无安装、无 launchd plist、无全局服务,不违反"不引入全局 daemon"的原则。

### 语义

取消等于进程终止。Agentbox 不注入任何协议级 cancel。

## 5. 错误行为

必须清晰区分四类错误:Agentbox 自身错误、Docker 错误、container provisioning 错误、真实 CLI 错误。不要统一成 "agent failed"。

Agentbox 自身失败时输出简洁可操作的信息:

```text
Agentbox: failed to start managed workspace container
workspace: /Users/alice/src/demo-app
container: demo-app-managed-a84d21c7e2f1
cause: docker: Error response from daemon: ...
hint: run `agentbox doctor`
details: agentbox logs a1b2c3d4
```

同时写详细 host 侧日志,错误信息记入 `error` 字段(`04` 第 4 节)。所有致命错误都发生在 `docker exec` 之前,此时 CLI 尚未接管终端,错误留在屏幕上可见。

配置错误同样给出文件、位置与下一步:

```text
Agentbox: config error: ~/.config/agentbox/config.toml:12: unknown key session.env_passthroug
hint: run `agentbox config check`
details: agentbox logs a1b2c3d4
```

## 6. 提示(notices)

提示用于配置有效、会话照常进行,但用户需要知道的情况。与之相对:配置无效是致命错误(第 5 节);可选项按设计不存在(白名单环境变量未设置、宿主 config 缺少某个白名单键、`optional` 附属文件缺失)既不是错误也不是提示,只在日志中可查。

| code | 来源 |
|---|---|
| `stale-image` | 容器镜像 label 与当前配置不一致(`02` 第 5 节) |
| `stale-grant` | 容器 grant 摘要与当前文件不一致(`02` 第 15.4 节) |
| `grant-error` | 已有容器复用时 grant 文件无效(`02` 第 15.4 节) |
| `dropped-proxy` | 旧 helper 或 proxy workspace 丢弃代理变量(第 2.2 节) |
| `proxy-forward-port` | 容器端口冲突，已改写代理变量端口 |
| `settings-skipped` | 调用者自带 `--settings`,投影整份让位,8.6 节的审批默认也不写入(`02` 第 8.3、8.6 节) |
| `statusline-dropped` | 宿主 Claude `statusLine` 或 Grok `ui.status_line` 引用宿主路径,未投影(`02` 第 8.3、8.5 节) |
| `codex-key-unsupported` | 宿主 Codex 白名单键的值类型不受支持(`02` 第 8.1 节) |
| `grok-key-unsupported` | 宿主 Grok 白名单键的值类型不受支持(`02` 第 8.5 节) |
| `grok-arg-unsupported` | 调用者 argv 含 managed 会话不支持的 Grok 模式(`--leader` / `--leader-socket`、`agent serve` / `headless` / `leader`);只提示,不拦截(`02` 第 8.5 节) |
| `grok-overlay-dropped` | 调用者设置了 `GROK_CONFIG` / `GROK_CONFIG_PATH`;managed 会话不支持 overlay,未转发,投影照常安装(`02` 第 8.5 节) |
| `agy-settings-skipped` | 调用者自带 `--settings`,Agy 投影整份让位,不写入审批默认与 `api-key` 模式的 `modelProvider`(`02` 第 8.6、8.7 节) |
| `agy-arg-unsupported` | 调用者 argv 含容器内不支持的 Agy 模式(`remote-control`、`mic-serve`、`--remote-control`、`--remote-agent`);只提示,不拦截(`02` 第 8.7 节) |
| `package-config-fallback` | 宿主 uv/pip/conda 配置源无法读取或解析,保留上一次生成的文件或忽略宿主设置;doctor 对该源报 error |
| `uv-cache-unavailable` | 已授权 uv 共享缓存不可用，附失败原因；运行 doctor，恢复依赖或宿主缓存后下次 managed 调用重挂。旧视图卸载后会话继续，uv 访问缓存报错；若无法卸载或无法取得锁且旧挂载仍在，拒绝本次 managed 调用，避免沿用旧视图 |
| `uv-link-unavailable` | 已授权 uv 的宿主代办或容器 listener 不可用，附失败原因并建议 doctor；非 uv 会话继续，uv 拒绝执行。下一次 managed 调用尝试恢复代办并重新检查 listener |
| `tool-fallback` | 宿主工具准备失败,本次使用已发布的旧版本(工具层计划 4.5) |
| `aux-protocol` | 容器 helper 协议不一致会拒绝会话，提示 upgrade 或安装较新 CLI(`02` 第 8.4 节) |
| `aux-file-skipped` | 可选附属文件存在但不可读或被宿主输入读取层拒绝(链接逃出容器可写路径、非普通文件、超过大小上限等),本次未投递;只含声明路径与原因,不含解析出的目标(`02` 第 8.4 节) |
| `config-warning` | 未归入上述 code 的其余配置告警,原文记录,保证告警不被丢弃 |
| `stale-hostname` | 容器 hostname 与推导值不一致,随下一次必要的换容器生效(`02` 第 3、6 节)。只是外观差异,只在 `list` / `status --details` / `doctor` 显示,不作为会话提示 |

uv 启动器对范围外、跨文件系统和 archive 不一致等自然失败打印 `uv-link: …; uv may copy this wheel`，并将 errno 交给 uv。代办断链、握手错误或 listener 探针未确认则终止此次 uv 调用，不能静默复制。`no_new_privs` 限制该进程树内 sudo；listener 在 uv 结束后关闭，脱离进程的链接调用随后返回 ENOSYS。

每条提示含 code、一句说明与修复动作,只含名字与路径,不含值。

显示方式取决于第 1.1 节的模式:

* **交互终端模式**:会话前不向 stderr 写提示——CLI 随即全屏接管终端,提示会被覆盖。CLI 退出后,shim 在转发退出码前向 stderr 输出汇总:
  ```text
  agentbox: 2 notices for this session (a1b2c3d4):
    stale-grant    grant changed since the container was created; run `agentbox grant apply`
    dropped-proxy  http_proxy points to loopback and was not forwarded
  ```
  shim 被信号终止时不输出汇总,提示仍在日志中;
* **管道模式**(AionUI 等):不写 stderr,避免在协议通道旁掺入 Agentbox 输出。提示只记入日志 `notices` 字段,用户经 `agentbox list` 的 NOTE 列、`agentbox logs` 或 `logs -f` 查看;
* `agentbox exec`、`upgrade` 等管理命令在终端运行,直接在 stderr 输出提示。

会话进行中实时显示(例如借用 Claude statusLine)需要改写用户的 statusLine 配置,侵入性过强,不采用。区分宿主与 managed 会话改由容器 hostname 承担(`02` 第 6 节):用户在 statusline 中加入显示 hostname 的部件,宿主与容器共用同一份配置。
