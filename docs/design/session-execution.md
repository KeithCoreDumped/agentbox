# 会话执行:docker exec、取消与错误

## 1. 调用形态

managed 调用(shim 发起的会话与 `agentbox exec`)等价于:

```text
docker exec
  -i
  [-t]                          仅交互终端模式,见 1.1
  -w <cwd>
  -e AGENTBOX_EXEC_ID=<exec-id>
  -e <env-name>                 值仅存在于 docker client 的 environment
  <container>
  /usr/local/bin/agentbox-exec -- <real cli absolute path> <original args...>
```

* stdin/stdout/stderr 字节级透传,docker CLI 负责 stdout/stderr demux(TTY 模式下 stderr 并入 stdout);
* Agentbox 不解析 Claude stream-json、Codex app-server JSON-RPC、ACP、tool calls 等任何协议内容;
* `-w` 用实际 cwd,不是 workspace root;
* exec 前先确认容器 running,必填的注入变量为空时直接失败。

### 1.1 TTY 分配

两类调用方对 TTY 的要求相反,由 shim 自身 stdio 区分,不做来源推断:

| 模式 | 判定 | `docker exec` | 理由 |
|---|---|---|---|
| 管道模式 | 其余一切情况 | `-i` | GUI 与后台调用方以管道(会话)或 null stdin(探测)运行 CLI,TTY 会引入 ANSI 与行编辑,破坏 NDJSON 等协议 |
| 交互终端模式 | stdin **且** stdout 均为终端 | `-i -t` | 用户在终端直接运行 CLI。无 TTY 时容器内 CLI 看到管道 stdin,会进入非交互模式(例如 claude 隐式 `--print`) |

约束:

* 判定使用真正的 isatty(`ioctl`),不得用 `ModeCharDevice`:`/dev/null` 也是字符设备,会导致 docker 报 "the input device is not a TTY";
* 两种模式只有三处差异:`-t`、docker client 直接持有终端作为 stdout、第 4 节 wrapper 的前台进程组;不得引入其他分支;
* 交互终端模式下 shim 把自身 stdout 的文件描述符原样交给 docker client,不经管道采样。docker client 从自己的 stdout 读取终端尺寸并在 SIGWINCH 时同步给容器;stdout 为管道时容器内伪终端尺寸为 `0 0`,CLI 退回 80×24 且不随窗口变化;
* 代价:该模式下 runtime 的 exec 失败(`-w` 不存在、可执行文件不存在)只出现在 stdout,无法按第 3 节归类为 provisioning 错误,只能原样显示并转发退出码;daemon 错误仍在 stderr,照常归类。exec 前的 running 检查与路径一致使这类失败罕见;
* stdin 为终端、stdout 为管道(如 `claude -p "..." | jq`)按管道模式处理;
* 交互终端模式下宿主终端由 docker client 置为 raw,Ctrl-C 以字节进入容器伪终端,由 CLI 自行处理,shim 收不到 SIGINT;关闭终端产生的 SIGHUP 仍走第 4 节反向 kill。

## 2. 环境变量转发

`docker exec` 不继承调用方环境,必须逐个 `-e` 转发。调用方经环境向 CLI 注入 API key、endpoint、`NO_COLOR`、`TERM` 等,漏传会直接改变 CLI 行为。

内置规则分两层维护:通用部分在 `internal/session/envrules`(终端与语言变量、大小写形式的 `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` / `ALL_PROXY`;拒绝 `PATH`、`HOME`、`USER`、`LOGNAME`、`SHELL`、`NODE_OPTIONS`、`AGENTBOX_*`),各 CLI 的允许与拒绝规则在各自桥包的 `envrules` 中,新增 CLI 只改该 CLI 的集成代码。所有 managed 会话与 `agentbox exec` 使用全部规则的并集,不按当前 CLI 收窄。全局与 workspace 的 `[session] env` 只能追加或以 `!` 拒绝,语法与合并规则见 [配置](../user/configuration.md#会话列表)。

* 内置拒绝项不可被任何层追加,优先于用户层;追加命中拒绝项是配置错误。
* 被拒绝的变量对所有下游视同未设置:不转发,不参与凭据网关登记与扣留,不参与 loopback 代理探测,不参与 `agy` 认证模式判断。
* `HOME`、`USER` 在容器创建时已固化,不可由会话环境覆盖。转发的值不进日志。

各 CLI 拒绝项的理由:`CODEX_HOME`、`CLAUDE_CONFIG_DIR`、`GROK_HOME`、`GROK_CONFIG_PATH`、`GROK_LOG_FILE`、`GROK_AUTH_PROVIDER_COMMAND`、`GOOGLE_APPLICATION_CREDENTIALS`、`ANTIGRAVITY_*` 会把宿主路径或宿主命令带入 Linux 容器,宿主配置由配置桥投影,不靠这些变量;`GROK_CONFIG` 是调用者 overlay,managed 会话不支持;`CODEX_API_KEY` / `CODEX_ACCESS_TOKEN` 会绕过 Codex 的单一凭据桥;`AGY_CLI_FORCE_FILE_TOKEN_STORAGE`、`AGY_CLI_DISABLE_AUTO_UPDATE` 由 Agentbox 在 `agy` 会话中固定注入;`AGY_ACCOUNT`、`AGY_ADC_AUTH`、`GOOGLE_GENAI_USE_VERTEXAI`、`AGY_LLM_GATEWAY_*` 属于不支持的认证路径。`AGENTBOX_CODEX_BASE_URL` 与 `AGENTBOX_CODEX_API_KEY` 是 Codex 配置桥的输入,由 shim 消费([agent 配置](agent-config.md#71-凭据来源)第 7.1 节)。

环境变量只是三类透传项目之一,CLI 配置键与附属配置文件见 [agent 配置](agent-config.md#1-边界)。

`network = "proxy"` 的 workspace 不转发任何 `*_proxy` 变量(大小写不敏感,包括 `NO_PROXY`);凭据网关开启时,内置规则中的已知 API key 与 endpoint 替换为会话 token 与网关地址,用户追加的变量按原值转发。见[网络代理](network-proxy.md#5-凭据网关)第 5 节。

### 2.1 值不进 Docker argv

禁止构造 `docker exec -e NAME=value`:Docker argv 可被同一宿主上的进程列表观察,会暴露 API key 及其他白名单值。

1. 对白名单完整过滤后,按名字覆盖的方式构造 `docker` 客户端进程的 `Cmd.Env`;
2. Docker argv 只追加 `-e NAME`;
3. Codex 配置桥解析出的 key 等由 Agentbox 注入的值走同一路径,但不经调用者白名单;
4. 对未设置的可选变量不生成 `-e NAME`;
5. 日志不记录 `Cmd.Env` 或任何环境变量值。

Docker CLI 的行为:客户端 environment 中存在 `NAME=value` 时,`docker exec -e NAME` 把值注入容器;不存在时容器内该变量不存在,而不是空字符串;宿主进程列表只显示 `-e NAME`。

### 2.2 宿主 loopback 代理转发

默认网络 workspace 中,值指向宿主 loopback 的代理变量经 `docker exec -i` 的 stdio 隧道转发:容器内 `agentbox-exec --tunnel` 只在宿主要求的端口上监听 127.0.0.1(并尽力监听 ::1),每个连接在 stdio 上开一个流;宿主 reaper 持有该 exec,为每个流拨号登记的宿主上游。宿主不新增网络监听,不涉及宿主代理的局域网开关与防火墙;bridge 容器经 `127.0.0.1` 或 `host-gateway` 都到不了 WSL2 mirrored 下的 Windows loopback,这是选择 stdio 隧道而非宿主 relay 的原因。

* 目标规范化:`localhost`、`*.localhost`、`0.0.0.0`、`::` 视为 127.0.0.1,其他 loopback IP 保持目标,不做 DNS 查询。端口缺省时 HTTP/HTTPS 为 80/443,SOCKS4/4a/5/5h 为 1080;未知 scheme 缺省端口时变量原样转发。
* 容器端口优先等于宿主端口,此时变量原样转发,写在 `git config`、`.npmrc` 中的同一地址也可用。端口已登记给其他目标或容器内已占用时分配随机端口,改写本次会话变量的 host:port(保留 userinfo、path、query),给出 `proxy-forward-port` 提示;IPv6 字面量目标一律改写为 127.0.0.1。
* 每容器最多 8 个不同上游,监听只增不减,容器停止后清空;超过上限以 95 失败,提示 `agentbox stop` 后重试。隧道准备失败以 92 失败,不退回直连。
* 容器 helper 协议低于 7 时不转发,给出 `dropped-proxy` 提示建议 `agentbox upgrade`;整体挂载 run 目录的旧布局容器不能建立控制 socket,以 92 拒绝并提示 upgrade。
* 宿主端只连登记表中的目标,每个流都重新校验目标是 loopback;容器无法请求任意宿主地址。容器内任意进程都可使用已登记的端口,与非 loopback 代理变量一致。
* 不读环境代理的程序仍可直连;不支持 UDP;指向 loopback 的 endpoint 变量(如 `ANTHROPIC_BASE_URL`)原样转发,不经隧道。
* 日志 `proxyForward` 只含变量名和容器端口,不记录 URL、用户名或密码。

隧道采用自写的简单分帧(`internal/tunnel`),多路复用 TCP 流,每流 256 KiB 字节窗口,支持半关闭。全部流共用一条 `docker exec` stdio,吞吐低于宿主直连。

## 3. 退出码

* 真实 CLI 正常启动后返回 non-zero,原样转发,不篡改 stderr;
* docker client 自身失败返回 125/126/127,与 CLI 同值不可区分。处理:exec 前先确认容器 running;exec 返回 125/126/127 且 stderr 或 stdout 开头为 docker 特征信息(`Error response from daemon`、`OCI runtime exec failed` 等)时判为 provisioning 错误。交互终端模式不采样 stdout(第 1.1 节);
* Agentbox 自身错误使用独立退出码 **90–99**,以 `Agentbox:` 前缀输出到 stderr。各码含义是对外约定,见 [故障排查](../user/troubleshooting.md#退出码);其中 92 为 provisioning / Docker 错误,95 为配置错误(含 workspace grant 无效、宿主 settings 无法解析、必需附属文件缺失);
* 用户在 CLI 启动前中断(如工具下载时按 Ctrl-C)不是错误,按 shell 惯例返回 130;shim 因 TERM/INT/HUP 结束会话时返回 128+信号。

## 4. 取消与孤儿清理

### 问题

调用方取消会话时可能直接对 shim 的进程组 SIGKILL,不先发 SIGTERM/SIGINT。宿主侧 `docker exec` 客户端被 SIGKILL 或 SIGTERM 后,容器内进程既收不到信号也收不到 stdin EOF,会无限期运行(`docker exec` 没有 `--sig-proxy`);只有客户端主动正常关闭 stdin 时 EOF 才会传播。宿主与容器在 macOS 上是两个内核,flock、POSIX 锁、FIFO、unix socket 都不穿过 bind mount,容器内无法直接观察宿主进程死亡。

### 方案

由内核在进程死亡时释放的资源是 flock,观察者放在宿主侧。

**shim 侧**

1. 生成 `exec-id`,在容器 run 目录 `rw/exec/<exec-id>.lock` 上持有 `LOCK_EX` flock,进程存活期间不释放;
2. 以 `docker exec` 启动 wrapper,等待其退出并转发 exit code;
3. 收到 SIGTERM/SIGINT/SIGHUP 时先反向 kill(`docker exec <container> agentbox-exec --kill <exec-id>`),再退出。这是快速路径,SIGKILL 由 reaper 兜底。

**容器内 `agentbox-exec` wrapper**

1. 启动真实 CLI 前,若 umask 为 0 则改为 022,其他取值保持不变,不提供配置项。OrbStack 上 `docker exec` 的进程 umask 为 0,workspace 中新建的文件在宿主会是 0666;
2. 把真实 CLI 放进独立进程组(`setpgid`),stdio 直接继承,不经手任何字节;stdin 为 wrapper 的 controlling tty(交互终端模式)时,还须把该进程组设为伪终端的前台进程组(`tcsetpgrp`),否则 CLI 读终端或切 raw 模式时收到 SIGTTIN/SIGTTOU 被挂起;
3. 把子进程 PID 写到 `/run/agentbox/exec/<exec-id>.pid`;
4. 等待子进程退出,以其 exit code 退出,并删除 pid 文件;
5. `--kill <exec-id>`:读取 pid 文件,对进程组先 TERM,宽限 5 秒后 KILL。

**宿主侧 reaper**

1. 每个容器一个 reaper,由 shim 在容器启动或发现 reaper 不在时启动:双重 fork 加 `setsid`,脱离任何 shim 的进程组,不会被调用方对进程组的清扫一并杀死;
2. reaper 对 run 目录根的 `reaper.lock` 持 flock 保证单例,shim 用 `LOCK_NB` 试锁判断其是否存活;
3. reaper 监视 `rw/exec/`,对每个 `<exec-id>.lock` 在独立 goroutine 中**阻塞式** flock。shim 死亡时内核释放锁,flock 立即返回,无需轮询;`rw/` 由容器可写,reaper 只经限定在 `rw/` 内的句柄访问它;
4. 拿到锁后撤销该 exec 的凭据网关登记,执行 `--kill`,删除该 exec 的 lock、pid 及全部 `<exec-id>.*` 文件;会话期凭据文件由 wrapper 在该 CLI 已无存活会话时清除;
5. 容器停止或被删除时退出;loopback 代理登记为空且 exec 目录空闲 5 分钟后退出。

reaper 同时承载第 2.2 节的隧道:控制 socket `reaper.sock` 与登记表 `proxy-forward.json`(均 0600)位于 run 目录根,该目录本身不挂进容器。登记非空时 reaper 常驻并持有一条隧道 exec,断开时退避重连并按登记重建监听;会话结束不撤销登记,因此会话启动的后台进程继续可用。容器 create/start 前及停止后清空登记。`tunnel.log` 按 1 MiB 轮转保留一份,只记端口与错误类别。Linux 上 `setsid` 不脱离 cgroup:systemd 停止服务或 logind 清理会话可能杀死 reaper,隧道中断到下一次会话或 `agentbox exec` 恢复,doctor 报告"登记非空而隧道异常"。

reaper 与容器同生命周期,无安装、无 launchd plist、无全局服务,不违反"不引入全局 daemon"的原则。取消等于进程终止,Agentbox 不注入任何协议级 cancel。

## 5. 错误行为

清晰区分四类错误:Agentbox 自身错误、Docker 错误、容器 provisioning 错误、真实 CLI 错误,不统一成 "agent failed"。Agentbox 自身失败时输出简洁可操作的信息,至少包含原因、下一步命令与 `agentbox logs <exec-id>`:

```text
Agentbox: failed to start managed workspace container
workspace: /Users/alice/src/demo-app
container: demo-app-a84d21c7e2f1
cause: docker: Error response from daemon: ...
hint: run `agentbox doctor`
details: agentbox logs a1b2c3d4e5f6
```

配置错误给出文件、位置与对应的检查命令(`config check`、`grant check` 或 `doctor`)。同时写详细宿主侧日志,原因记入 `error` 字段([宿主状态](host-state-and-logging.md#4-执行日志)第 4 节)。所有致命错误都发生在 `docker exec` 之前,CLI 尚未接管终端,错误留在屏幕上可见。cause 已给出恢复命令(如未完成的维护指向 `agentbox reset`)时不再附加 doctor 提示。

## 6. 进度与提示(notices)

**进度**:容器创建、拉取镜像、启动,以及容器落后于配置时的"运行 `agentbox upgrade` / `grant apply`"一行,在 exec 之前写到 stderr,两种模式相同;stdout 留给 CLI。运行中且无待处理项的容器不输出任何内容。

**提示**用于配置有效、会话照常进行,但用户需要知道的情况。配置无效是致命错误(第 5 节);可选项按设计不存在(白名单变量未设置、宿主 config 缺少某个白名单键、`optional` 附属文件缺失)既不是错误也不是提示,只在日志中可查。每条提示含 code 与一句说明,只含名字与路径,不含值;`agentbox logs` 按 code 给出修复建议。

| 来源 | code |
|---|---|
| 容器落后于镜像或 grant | `upgrade` |
| 代理变量 | `dropped-proxy`、`proxy-forward-port` |
| 代理 workspace 与凭据网关 | `proxy-down`、`route-missing`、`stale-proxy`、`gateway-withheld`、`gateway-bypassed`([网络代理](network-proxy.md#6-诊断)) |
| CLI 配置桥([agent 配置](agent-config.md)) | `settings-skipped`、`agy-settings-skipped`、`statusline-dropped`、`codex-key-unsupported`、`grok-key-unsupported`、`grok-arg-unsupported`、`grok-overlay-dropped`、`agy-arg-unsupported` |
| 附属文件 | `aux-file-skipped`(可选文件不可读或被宿主输入读取层拒绝)、`aux-protocol`(helper 协议不一致且只涉及可选文件;涉及必需文件时以 92 失败) |
| 工具层与包管理 | `tool-fallback`、`package-config-fallback`、`uv-cache-unavailable`、`uv-link-unavailable`、`uv-host-missing` |
| 其余 | `config-warning`:未归类的告警原文记录,保证告警不被丢弃 |

`list`、`status`、`doctor` 另有容器级说明(如 `stale-grant`、`grant-error`、`stale-hostname`、`home-error`),不作为会话提示。已有容器的 grant 文件无效时会话以 95 失败,而不是提示。

uv 相关提示的语义:共享缓存不可用时会话继续而 uv 访问缓存报错;旧缓存视图无法卸载或无法取锁且旧挂载仍在时拒绝本次 managed 调用,避免沿用旧视图。硬链接代办或容器 listener 不可用时非 uv 会话继续,uv 拒绝执行,下一次 managed 调用尝试恢复。容器内 uv 启动器对范围外、跨文件系统等自然失败打印 `uv-link: …; uv may copy this wheel` 并把 errno 交给 uv;代办断链、握手错误或 listener 未确认则终止该次 uv 调用,不静默复制。

显示方式取决于第 1.1 节的模式:

* **交互终端模式**:会话前不写提示,CLI 随即全屏接管终端,提示会被覆盖。CLI 退出后、转发退出码前,shim 向 stderr 输出汇总:
  ```text
  agentbox: 2 notices for this session (a1b2c3d4e5f6):
    upgrade        the container differs from the workspace grant; run `agentbox grant apply`
    dropped-proxy  http_proxy points to loopback and was not forwarded; run agentbox upgrade to enable forwarding
  ```
  shim 被信号终止时不输出汇总,提示仍在日志中;
* **管道模式**:提示不写 stderr,避免在协议通道旁掺入额外输出。只记入日志 `notices` 字段,用户经 `agentbox list` 的 NOTE 列、`agentbox logs` 或 `logs -f` 查看;
* `agentbox exec`、`upgrade` 等管理命令在终端运行,直接在 stderr 输出提示。

会话进行中实时显示(例如借用 Claude statusLine)需要改写用户的 statusLine 配置,侵入性过强,不采用。区分宿主与 managed 会话改由容器 hostname 承担([workspace](workspace.md#3-identity容器名与-hostname)第 3 节):用户在 statusline 中加入显示 hostname 的部件,宿主与容器共用同一份配置。
