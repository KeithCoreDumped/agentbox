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
* 镜像由仓库内 `image/Dockerfile` 定义,包含 Claude Code、Codex CLI、`agentbox-exec` wrapper、`tini`(经 `--init` 使用)以及基础开发工具;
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
* 不 bind mount 宿主 `~/.claude`、`~/.codex`、`~/.config`;
* MVP **只做 API key 环境变量透传**,不做 OAuth 登录。透传白名单在 `config.toml`:
  ```toml
  [session.env_passthrough]
  keys = ["ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL", "OPENAI_API_KEY", "OPENAI_BASE_URL"]
  ```
  这些变量在每次 `docker exec` 时以 `-e` 传入,不写进容器 env、label 或日志;
* 已知限制:macOS Claude 的 OAuth 凭据在 Keychain,无法进入容器;非 TTY 的 exec 也无法完成 OAuth 流程。订阅额度在容器内不可用。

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
