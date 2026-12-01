# Shim 机制与 routing

## 1. 安装布局

Agentbox 不修改真实 CLI 的二进制,不覆盖其安装位置。

```text
~/.local/bin/agentbox              主 executable
~/.local/lib/agentbox/bin/         私有 shim 目录
    claude  → agentbox
    codex   → agentbox
    grok    → agentbox
```

shim 用 symlink 或 hardlink 指向 Agentbox binary(Windows 用 `.exe` 副本)。用户把 shim 目录放到 login shell PATH 的靠前位置;AionCore 会读取 login shell PATH,因此同样生效。

安装流程最后执行 `agentbox setup`,生成带说明的 `~/.config/agentbox/config.toml` 模板;文件已存在时不覆盖(`04` 第 3.2 节)。模板缺失不是错误,运行时使用内置默认值。

**禁止**在 `~/.local/bin` 或其他 PATH 目录放置 `claude`、`codex`、`grok` 的 shim,只允许存在于私有 shim 目录。这是递归护栏的前提。

## 2. 角色判定

程序按以下顺序判定角色:

1. `basename(argv[0])`,去掉 login shell 添加的前导 `-`;
2. 若不是已知角色,取 `basename(os.Executable())`;
3. 均无法识别时按 `agentbox` 处理。

已知角色:`agentbox`、`claude`、`codex`、`grok`。

## 3. Host passthrough

默认行为应尽可能等价于未安装 Agentbox。未满足 managed 条件的调用一律转发到真实宿主 CLI:

1. 从 PATH 移除私有 shim 目录;
2. 逐个候选解析真实 CLI,并对每个候选做 **同一文件判定**(`os.SameFile`,兼容 hardlink);与自身相同的候选跳过;
3. 不使用长期缓存的绝对路径,每次重新解析;
4. 把 **sanitize 后的 PATH** 写入子进程环境(真实 CLI 常是 shell/node wrapper,会再次查 PATH);
5. 原样转发 argv,其余环境尽量保留;
6. Unix 用 `syscall.Exec` 做进程替换(fd、进程组、信号、exit code 天然透传);Windows 用 spawn + wait。

真实 CLI 不存在时,行为与命令不存在一致:stderr 输出 `claude: command not found` 风格信息,exit 127,并写一条日志。不要输出 Agentbox 前缀的错误。

因为进程替换后无法再记录任何信息,host passthrough 只写一条 `start` 记录。完整生命周期记录只适用于 managed 路径。

## 4. 递归护栏

三层护栏必须全部实现:

| 护栏 | 作用 |
|---|---|
| 同一文件判定 | 解析真实 CLI 时跳过自身 |
| `AGENTBOX_SHIM_DEPTH` | 每经过一次 shim 加一,超过 3 直接报错退出,防止死循环 |
| `AGENTBOX_MANAGED=1` | 容器内环境变量;shim 检测到它时无条件 host passthrough |

镜像不得安装 `claude`、`codex`、`grok` 或其 shim；它们由只读统一工具层提供。`docker exec` 使用具体版本的绝对路径 `/opt/agentbox/tools/<tool>/<version>-<identity>/bin/<cmd>`（不经 `current`，避免刷新与启动之间被并发发布切换），Grok 为 native ELF。容器终端 PATH 中的 `/run/agentbox/ro/tools/bin/<cmd>` 指向 `/opt/agentbox/tools/<tool>/current/bin/<cmd>`。

`AGENTBOX_MODE` 在 exec 真实 CLI 前从环境中删除,不向下传递;`AGENTBOX_SHIM_DEPTH` 相反——每次经过 shim 时加一并**替换写入**子进程环境(不产生重复变量)。若在进入真实 CLI 前删除该计数,每层 shim 看到的都是 0,递归护栏永远无法触发;传播后,一旦 shim 意外再次命中自身(如布局被破坏、存在 agentbox 副本),嵌套调用在超过 3 层时报错退出。

## 5. Host CLI 更新

`claude update`、`brew upgrade`、`npm update` 必须正常工作。Agentbox 不实现任何 host-side updater。经过 shim 的 `claude update` 走 host passthrough。

每次 managed 调用前将宿主当前 CLI 刷新到工具层；宿主升级不触发容器重建。容器内安装目标被只读空挂载覆盖，更新应在宿主完成。

## 6. Routing 判定

shim 收到调用后按以下顺序决定,命中即停止:

1. `AGENTBOX_MANAGED=1` → host(容器内递归护栏);
2. `AGENTBOX_MODE=host` / `AGENTBOX_MODE=managed` 显式 override;
3. argv 命中该 CLI 的 **host-management 白名单** → host;
4. argv 是 **版本探测**(`--version` / `-v` / `--version` 为唯一参数)→ 见第 8 节;
5. canonical cwd 命中某个 managed workspace root(最长前缀匹配)→ managed;
6. 其余 → host。

不做基于进程祖先的来源推断。实测表明 AionCore 的探测调用不带 workspace cwd,真实会话以 workspace 为 cwd,仅凭 cwd 即可区分。

### 配置无效时

`config.toml` 不可读、语法错误、含未知键或规则不满足(`04` 第 3.2 节)时,不回退默认值。按调用分三种情况:

| 调用 | 行为 |
|---|---|
| canonical cwd 不命中 managed root,且未强制 managed 模式 | host passthrough |
| 版本探测(第 8 节) | 全局配置错误只记日志，仍执行宿主版本探测 |
| cwd 命中 managed root,或 `AGENTBOX_MODE=managed` | 以退出码 95 失败,stderr 输出配置错误与 `agentbox logs` 提示(`03` 第 5 节),包括本应命中 host-management 白名单的调用——白名单本身来自无效配置 |

routing 先判定 `AGENTBOX_MANAGED=1` 与显式 host 模式，随后确定 managed root。正常调用读取全局配置；命中 managed root 时，同时读取该 workspace 的会话列表，按生效的宿主命令列表复判。workspace 会话列表有误时以 95 失败，提示运行 `agentbox doctor`。

### host-management 白名单

每个 CLI 有一份内置列表。全局配置和 workspace 文件的 `[routing.host_commands]` 都可追加命令，或用 `!命令` 精确拒绝。任一层拒绝都优先；未知 CLI 名是配置错误。

```toml
[routing.host_commands]
claude = ["update", "doctor", "login", "logout", "auth", "mcp", "config", "setup-token", "--help", "-h"]
codex  = ["login", "logout", "mcp", "completion", "completions", "update", "--help", "-h"]
grok   = ["update", "login", "logout", "mcp", "plugin", "setup",
          "completions", "doctor", "leader", "clone", "cursor-worker",
          "--help", "-h"]
agy    = ["update", "install", "changelog", "help", "--help", "-h", "--version"]
```

`grok version`(子命令)不按版本探测处理,命中 managed root 时在容器内执行;`grok --version` / `-v` 仍走第 8 节。stdout 形如 `grok 1.0.41 (4220f3b224a6)`。

匹配规则:argv 第一个非 flag 参数等于白名单项,或 argv 只包含白名单中的 flag。未知子命令一律按 workspace policy 走,不做智能推断。

### managed workspace 匹配

* `agentbox manage PATH` 把 canonical path 写入 host 侧状态(见 `04`);
* cwd 先 canonicalize,再与所有 managed root 做路径前缀匹配,最长者胜出;
* 允许嵌套 managed root,内层胜出;
* identity、mount、容器名均基于命中的 **root**,`docker exec -w` 使用实际 cwd。

不在项目目录写 `.agentbox` 或任何 repo metadata。

## 7. Probe 与临时目录

AionUI 的 Test Connection 与后台重检都是 `<解析出的绝对路径> --version`,不带 workspace cwd。因此:

* `--version` 永远不触发 workspace 容器的创建;
* 任何 cwd 不命中 managed root 的调用都走 host;
* 未来若需 ephemeral probe container,必须 `--rm`。

Agentbox 不伪造任何 capability 输出。

## 8. 版本探测规则

`--version` / `-v` 始终 host passthrough，不查询 Docker 或创建容器。managed 会话使用宿主当前版本的 CLI：Linux 硬链接宿主安装，macOS 下载同版本 Linux 产物（ccstatusline 在两种宿主上都复用宿主安装）。宿主不存在或安装布局不受支持的 CLI 在容器内也不可用，由 doctor 报告。

因此不再比较镜像 CLI 与宿主版本，也不保留“镜像内 CLI 不得比宿主新”的约束。工具层刷新、PATH 链接和发布时替换（只保留当前与上一个版本）见 [统一工具层计划](../plans/261025-unified-tool-layer.md)。
