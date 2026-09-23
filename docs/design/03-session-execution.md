# 会话执行:docker exec、取消与错误

## 1. 调用形态

managed 调用等价于:

```text
docker exec
  -i
  -w <cwd>
  -e AGENTBOX_EXEC_ID=<exec-id>
  -e <env-name>                 值仅存在于 docker client 的 environment
  <container>
  /usr/local/bin/agentbox-exec -- <real cli absolute path> <original args...>
```

* 不分配 TTY。AionCore 全程 piped stdio,分配 TTY 会引入 ANSI 与行编辑,破坏 NDJSON 协议;
* stdin/stdout/stderr 字节级透传,docker CLI 负责 stdout/stderr demux;
* Agentbox 不解析 Claude stream-json、Codex app-server JSON-RPC、tool calls、slash commands 等任何协议内容;
* `-w` 用实际 cwd,不是 workspace root。

## 2. 环境变量转发

`docker exec` 不继承调用方环境,必须逐个 `-e` 转发。AionCore 通过环境向 CLI 注入 API key、`ANTHROPIC_*`、`NO_COLOR`、`TERM` 等,漏传会直接改变 CLI 行为。

默认白名单:

```toml
[session.env_passthrough]
keys = ["ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL",
        "NO_COLOR", "TERM", "LANG", "LC_ALL", "http_proxy", "https_proxy", "no_proxy",
        "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"]
prefixes = ["ANTHROPIC_", "AIONUI_", "CLAUDE_", "CODEX_"]
```

不转发:`PATH`、`HOME`、`AGENTBOX_*`(容器 create 时已固化)、`NODE_OPTIONS`、`SHELL`、其他未列出的变量。转发的值不进日志。

`CODEX_HOME`、`CODEX_API_KEY`、`CODEX_ACCESS_TOKEN` 即使被 `CODEX_` 前缀命中也必须拒绝转发。前者会把宿主路径错误带入 Linux 容器,后两者会绕过 `02` 第 8 节的单一凭据桥。`AGENTBOX_CODEX_BASE_URL` 是宿主配置桥输入,由 shim 消费;它不作为普通 passthrough 变量进入容器。

### 2.1 值不进 Docker argv

禁止构造 `docker exec -e NAME=value`。Docker argv 可被同一宿主上的进程列表观察,这会暴露 API key、AionUI runtime/bridge token 及其他白名单值。

正确实现是:

1. 对白名单做完整过滤后,用按名字覆盖的方式构造 `docker` 客户端进程的 `Cmd.Env`;
2. Docker argv 仅追加 `-e NAME`,不携带值;
3. Agentbox 生成的 `AGENTBOX_CODEX_API_KEY` 也遵循同一路径,但它不来自调用者白名单;
4. 必填值在执行 Docker 前检查;对未设置的可选变量不生成 `-e NAME`;
5. 日志不记录 `Cmd.Env` 或任何环境变量值。

2026-09 在 OrbStack/Docker CLI 上实测:

* 客户端 environment 存在 `NAME=value` 时,`docker exec -e NAME` 会将值正确注入容器;
* 客户端 environment 不存在 `NAME` 时,容器内该变量不存在,而不是空字符串;
* 宿主进程列表只显示 `docker exec -e NAME ...`,不显示值。

## 3. 退出码

* 真实 CLI 正常启动后返回 non-zero,原样转发,不篡改 stderr;
* docker client 自身失败返回 125/126/127,与 CLI 同值不可区分。处理:exec 前先 `docker inspect` 确认容器 running;exec 返回 125/126/127 且 stderr 以 docker 特征信息开头(`Error response from daemon`、`OCI runtime exec failed`、`exec: "..."`)时判为 provisioning 错误;
* Agentbox 自身错误使用独立退出码 **90–99**,并以 `Agentbox:` 前缀输出到 stderr。

## 4. 取消与孤儿清理

### 问题

AionCore 取消会话的方式是协议内 interrupt,超时后对 shim 的**进程组 SIGKILL**,从不发 SIGTERM/SIGINT。在 OrbStack 上实测,宿主侧 `docker exec` 客户端被 SIGKILL 或 SIGTERM 后,容器内进程既收不到信号也收不到 stdin EOF,会无限期运行。只有客户端主动正常关闭 stdin 时 EOF 才会传播。

同时,宿主 macOS 与容器 Linux 是两个内核,flock、POSIX 锁、FIFO、unix socket 都不会穿过 bind mount(已实测),容器内无法直接观察宿主进程死亡。

### 方案

由内核在进程死亡时释放的资源是 flock,观察者放在宿主侧。

**shim 侧**

1. 生成 `exec-id`,在 `~/.local/state/agentbox/run/<container>/exec/<exec-id>.lock` 上持有 `LOCK_EX` flock,进程存活期间不释放;
2. 以 `docker exec` 启动 wrapper,等待其退出并转发 exit code;
3. 收到 SIGTERM/SIGINT/SIGHUP 时,先执行反向 kill(`docker exec <container> agentbox-exec --kill <exec-id>`),再退出;这是快速路径,SIGKILL 场景由 reaper 兜底。

**容器内 `agentbox-exec` wrapper**

1. 把真实 CLI 放进独立进程组(`setpgid`),stdio 直接继承,不经手任何字节;
2. 把子进程 PID 写到 `/run/agentbox/exec/<exec-id>.pid`;
3. 等待子进程退出,以其 exit code 退出,并删除 pid 文件;
4. `--kill <exec-id>` 模式:读取 pid 文件,对进程组先 TERM,宽限 5 秒后 KILL。

**宿主侧 reaper**

1. 每个容器一个 reaper 进程,首次创建容器或发现 reaper 不在时由 shim 启动:双重 fork 加 `setsid`,父进程变为 launchd/init,因而不在任何后续 shim 的进程组与 AionCore 的后代快照中,不会被一并清扫;
2. reaper 对 `run/<container>/reaper.lock` 持 flock 保证单例,shim 用 `LOCK_NB` 试锁判断其是否存活;
3. reaper 监视 `run/<container>/exec/` 目录,对每个 `<exec-id>.lock` 在独立 goroutine 中做**阻塞式** flock。shim 死亡(正常或 SIGKILL)时内核释放锁,flock 立即返回,无需轮询;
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
```

同时写详细 host 侧日志。
