# AionUI 集成:实测结论与设计约束

以下结论来自 2026-09 对 `iOfficeAI/AionUi`(v2.2.2,Electron)与 `iOfficeAI/AionCore`(Rust 后端 `aioncore`)源码的阅读,以及在 OrbStack 上的实验。AionUI 升级后需重新核实。

## 1. 进程结构

AionUI 2.x 不自己启动 CLI,由 bundled 的 `aioncore` 二进制负责。shim 的父进程是 `aioncore`。

PATH 修复有两层:Electron 侧 `fix-path`,AionCore 侧读取交互式 login shell 的 PATH,并在末尾追加 `~/.local/bin`、`~/.cargo/bin` 等 fallback。因此 shim 目录只要在 login shell PATH 中靠前即可被拦截;`~/.local/bin` 排在最后,不会抢先。

## 2. 各 CLI 的启动方式

| CLI | 启动方式 | 可否经 shim |
|---|---|---|
| Claude Code | `which claude`,PATH 解析,不使用 Claude Agent SDK,不 bundle | 可 |
| Codex | `which codex`,`codex app-server`,追加 `-c shell_environment_policy.inherit=all` | 可 |
| Grok Build | AionUI 自带 Node 的 `npx -y @xai-official/grok@<pinned>`,ACP over stdio | 默认不可;把 `command_override` 指到 `~/.local/lib/agentbox/bin/grok` 后可 |

Claude 会话 argv 形如 `claude --print --input-format stream-json --output-format stream-json --verbose --include-partial-messages --replay-user-messages [--session-id|--resume] ...`,长驻进程,prompt 每轮从 stdin 送入。Codex app-server 同样长驻并多路复用多个 thread。

AionUI 设置中支持每 agent 的 `command_override` 绝对路径。若 PATH 方案失效,可让用户把 claude/codex 指向 shim 路径作为 Plan B。Grok 的正式 GUI 路径就是把 `command_override` 指到 shim,参数保持 AionCore 的 ACP argv(预期 `agent stdio`)。

## 3. workspace 与 cwd

AionCore 通过 `Command::current_dir` 把 session workspace 设为 CLI 的 cwd,不用 `--cwd` 之类参数。cwd 必须存在且为目录。这是 Agentbox routing 的唯一依据。

## 4. 版本探测

三条路径都执行 `<绝对路径> --version`,**均不设 workspace cwd**:

1. Test Connection 与后台 30 秒重检共用同一函数,stdin=null,`NO_COLOR=1`、`TERM=dumb`,剥离 `NODE_OPTIONS`、`CLAUDECODE`;
2. spawn 前的 flag 门控(如 `--thinking-display`)独立再跑一次,结果按二进制路径缓存于进程内,aioncore 重启前不失效;
3. 版本漂移提示。

解析行为:

* 门控:取整个 stdout 的第一个空白分隔 token,必须是 `major.minor.patch`;
* 探测:取第一非空行,原样显示在 UI 的漂移提示中;
* 三者成功路径都不读 stderr,非空 stderr 不判失败;
* 探测失败或解析不出时,门控回退为保守(省略新 flag),会话照常启动。

由此得出 `01` 第 8 节的规则:stdout 原样透传 CLI 的版本输出(现为宿主 CLI,host passthrough),说明行只放 stderr。

## 5. 取消与进程清理

AionCore 的取消顺序:协议内 `control_request{subtype:"interrupt"}` → 超时 → 对子进程**进程组 SIGKILL** 并按事前快照清扫逃逸后代;`ManagedProcess` drop 时也无条件 group SIGKILL;跨重启有 pid+start_time 冷回收。全程不发 SIGTERM/SIGINT。

`docker exec` 无 `--sig-proxy`。实测 OrbStack 上客户端被 SIGKILL/SIGTERM 后容器内进程无信号、无 EOF、持续运行;flock 与 POSIX 锁不跨 bind mount。因此需要 `03` 第 4 节的宿主侧 reaper。

## 6. 对设计的直接约束

* routing 只看 cwd,不做进程祖先检测;
* AionCore 的会话与探测均不给 shim 终端 stdio,因此永远走 `03` 第 1.1 节的管道模式(不分配 TTY);
* probe 不带 cwd,天然不会为临时目录创建容器;
* `docker exec` 必须白名单转发 AionCore 注入的环境变量;
* 环境变量值必须放在 Docker 客户端进程的 environment 中,argv 只使用 `docker exec -e NAME`;已在 OrbStack 实测值可正确传入且不出现在进程参数中;
* Codex 凭据按 `02` 第 8.1 节解析:默认沿用宿主 Codex 的 endpoint 与 `$CODEX_HOME/auth.json`,AionUI 无需任何配置;需要 managed 会话使用独立凭据时,在 AionUI 自定义环境变量(或 shell 环境)中同时提供 `AGENTBOX_CODEX_BASE_URL` 与 `AGENTBOX_CODEX_API_KEY`;
* AionCore 为 Codex 追加的 legacy `shell_environment_policy.include_only=[]` 必须与 Agentbox 对 `AGENTBOX_CODEX_API_KEY` 的 legacy `exclude` 兼容;两者迁移到 filters map 时需同步迁移;
* Grok:GUI 经 `command_override` 指向 shim;终端经 PATH shim。默认 npx 仍不进容器;
* host 与容器两套 `$HOME`,`--session-id/--resume` 在 managed/unmanaged 间切换时会失效,记为已知限制。

## 7. 未验证事项

* 非 TTY `docker exec -i` 下 stdin 正常 EOF 对 `codex app-server` 与 claude stream-json 的传播行为(实验只验证了 `cat`);
* `docker exec -t` 下容器内进程是否为 session leader 并持有伪终端作为 controlling tty(`03` 第 4 节 wrapper 的 `tcsetpgrp` 依赖此点;runc 的预期行为如此,未在 OrbStack 实测);
* AionUI 版本升级后以上结论是否仍成立。
