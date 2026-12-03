# Shim 机制与 routing

## 1. 安装布局

Agentbox 不修改真实 CLI 的二进制,不覆盖其安装位置。

```text
~/.local/bin/agentbox              主 executable
~/.local/lib/agentbox/bin/         私有 shim 目录
    claude  → agentbox
    codex   → agentbox
    grok    → agentbox
    agy     → agentbox
```

`agentbox setup`(安装脚本最后调用)在私有 shim 目录中建立指向自身的 symlink,只替换已有的 symlink,不覆盖手工放置的同名文件;随后生成带说明的 `config.toml` 模板,文件已存在时不覆盖。模板缺失不是错误,运行时使用内置默认值。用户把 shim 目录放到 login shell PATH 的靠前位置;读取 login shell PATH 的 GUI 与后台调用方同样经过 shim。不经 PATH 解析 CLI 的调用方,把其 CLI 路径配置为 shim 目录中的同名入口即可。

**禁止**在 `~/.local/bin` 或其他 PATH 目录放置 CLI 名字的 shim,只允许存在于私有 shim 目录。这是递归护栏的前提。

## 2. 角色判定

1. `basename(argv[0])`,去掉 login shell 添加的前导 `-`;
2. 若不是已知角色,取 `basename(os.Executable())`;
3. 均无法识别时按 `agentbox` 处理。

已知角色:`agentbox`、`claude`、`codex`、`grok`、`agy`。

## 3. Host passthrough

默认行为应尽可能等价于未安装 Agentbox。未满足 managed 条件的调用一律转发到真实宿主 CLI:

1. 从 PATH 移除私有 shim 目录;
2. 逐个候选解析真实 CLI,并对每个候选做**同一文件判定**(`os.SameFile`,兼容 hardlink),与自身相同的候选跳过;
3. 不缓存绝对路径,每次重新解析;
4. 把 sanitize 后的 PATH 写入子进程环境(真实 CLI 常是 shell/node wrapper,会再次查 PATH);
5. 原样转发 argv,其余环境尽量保留;
6. Unix 用 `syscall.Exec` 做进程替换,fd、进程组、信号、exit code 天然透传。

真实 CLI 不存在时,行为与命令不存在一致:stderr 输出 `claude: command not found` 风格信息,exit 127,不带 Agentbox 前缀。进程替换后无法再记录任何信息,因此 host passthrough 只在 exec 前写一条 `passthrough` 记录;完整生命周期记录只适用于 managed 路径。

## 4. 递归护栏

三层护栏必须全部存在:

| 护栏 | 作用 |
|---|---|
| 同一文件判定 | 解析真实 CLI 时跳过自身 |
| `AGENTBOX_SHIM_DEPTH` | 每经过一次 shim 加一,超过 3 以退出码 91 失败,防止死循环 |
| `AGENTBOX_MANAGED=1` | 容器内环境变量;shim 检测到它时无条件 host passthrough |

`AGENTBOX_MODE` 在 exec 真实 CLI 前从环境中删除,不向下传递;`AGENTBOX_SHIM_DEPTH` 相反,每次经过 shim 加一并替换写入子进程环境。若在进入真实 CLI 前删除该计数,每层 shim 看到的都是 0,护栏永远无法触发。

镜像不安装任何 CLI 或其 shim;CLI 由只读统一工具层提供。`docker exec` 以具体版本目录下的绝对路径启动 CLI,不经 `current` 链接,避免刷新与启动之间被并发发布切换;容器终端 PATH 中的入口才经 `current` 解析。

## 5. Host CLI 更新

`claude update`、`brew upgrade`、`npm update` 必须正常工作,Agentbox 不实现宿主侧 updater;经过 shim 的 `claude update` 命中宿主命令白名单。每次 managed 调用前把宿主当前 CLI 刷新到工具层,宿主升级不触发容器重建;容器内的安装目标被只读空挂载覆盖,更新只能在宿主完成。

## 6. Routing 判定

按以下顺序决定,命中即停止:

1. `AGENTBOX_MANAGED=1` → host(容器内递归护栏);
2. `AGENTBOX_MODE=host` / `AGENTBOX_MODE=managed` 显式 override,其他取值忽略;
3. argv 命中该 CLI 的**宿主命令白名单** → host;
4. argv 是**版本探测**(`--version` 或 `-v` 为唯一参数)→ host(第 8 节);
5. canonical cwd 命中某个 managed workspace root(最长前缀匹配)→ managed;
6. 其余 → host。

不做基于进程祖先的来源推断:调用方以 workspace 为 cwd 启动会话,探测与其他调用不在 workspace 内,仅凭 cwd 即可区分。

### 两层配置与失败

workspace 登记表不可读时以 93 失败,不 passthrough:无法区分 managed 与否时,放行可能让调用在隔离之外运行。

routing 先用内置默认判定 `AGENTBOX_MANAGED=1` 与显式 host 模式,随后确定命中的 managed root,读取全局 `config.toml`;命中 managed root 时再读取该 workspace 文件中的会话列表,按合并后的宿主命令白名单复判。

配置不可读、语法错误、含未知键或规则不满足时,不回退默认值:

| 调用 | 行为 |
|---|---|
| cwd 不命中 managed root,且未强制 managed 模式 | host passthrough |
| 版本探测 | 配置错误只记日志,仍执行宿主版本探测 |
| cwd 命中 managed root,或 `AGENTBOX_MODE=managed` | 以退出码 95 失败,stderr 给出错误、对应的检查命令与 `agentbox logs` 提示,包括本应命中宿主命令白名单的调用,因为白名单本身来自无效配置 |

workspace 会话列表有误时同样以 95 失败,提示 `agentbox doctor`。`AGENTBOX_MODE=managed` 而 cwd 不在任何 managed workspace 内时以 94 失败。

### 宿主命令白名单

每个 CLI 有一份内置列表(`internal/config` 的默认值),覆盖登录、更新、MCP 管理、帮助等宿主管理命令。全局配置与 workspace 文件的 `[routing.host_commands]` 只能追加或以 `!` 精确拒绝,任一层拒绝优先;语法与合并规则见 [配置](../user/configuration.md#会话列表)。

匹配规则:argv 第一个非 flag 参数等于白名单项,或 argv 只包含白名单中的 flag。空 argv 不算命中,裸 `claude` 仍走 workspace 判定。未知子命令一律按 workspace 走,不做智能推断。`grok version`(子命令)不是版本探测,命中 managed root 时在容器内执行。

### managed workspace 匹配

* `agentbox manage PATH` 把 canonical path 写入宿主侧登记表([宿主状态](host-state-and-logging.md#2-managed-workspace-登记)第 2 节);
* cwd 先 canonicalize,再与所有 managed root 做路径前缀匹配,最长者胜出,允许嵌套;
* identity、mount、容器名均基于命中的 root,`docker exec -w` 使用实际 cwd。

不在项目目录写 `.agentbox` 或任何 repo metadata。

## 7. 探测与临时目录

GUI 类调用方常以 `<绝对路径> --version` 检测 CLI,且不带 workspace cwd;后台重检可能周期性重复。因此:

* `--version` 永远不触发容器创建,也不查询 Docker;
* cwd 不命中 managed root 的调用都走 host,临时目录中的检测不会留下容器;
* Agentbox 不伪造任何 capability 输出。

## 8. 版本探测

`--version` / `-v` 始终 host passthrough,输出就是宿主 CLI 的版本。managed 会话经统一工具层使用宿主当前版本的 CLI,宿主不存在或安装布局不受支持的 CLI 在容器内也不可用:宿主找不到该 CLI 时 managed 调用在 provisioning 之前以 127 失败并给出 `Agentbox:` 前缀的说明,布局问题由 doctor 报告;因此宿主与容器之间没有版本差异需要探测或比较。工具层的刷新、发布与保留规则见[工具层](tool-layer.md#4-填充与发布)第 4、5 节。
