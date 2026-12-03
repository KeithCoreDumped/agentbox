# 运行用户、sudo 与 rootless

容器内的用户名与 `$HOME` 与宿主一致，宿主上由容器产生的文件归宿主用户所有。实现方式随 Docker daemon 模式不同：rootful 下容器 uid 与宿主 uid 一一对应，rootless 下只有容器 UID 0 映射到宿主用户。对外说明见[用户文档](../user/gpu.md#rootless-docker)。

## 1. 镜像与容器用户

镜像构建时删除继承的 `node` 用户、组及 `/home/node`，不设置 `USER` 或 `ENV HOME`，使 uid/gid 1000 等常见宿主 uid 不与镜像账户冲突。容器只由 Agentbox 创建并显式指定用户：

| 项目 | rootful | rootless |
|---|---|---|
| `--user` | 宿主 `uid:gid` | `0:0`（映射当前宿主用户） |
| 宿主文件属主 | 容器 uid = 宿主 uid | 容器 UID 0 映射宿主 uid，新文件属宿主 `uid:gid` |
| 用户名、`HOME` | 宿主值 | 宿主值（UID 0 的首条 passwd 条目） |
| 组名 | 不强求一致（macOS gid 20 在 Debian 中为 `dialout`，沿用） | gid 0 仍为 `root` |

宿主用户名与 HOME 经容器环境 `USER` / `HOME` 在 create 时固化；`docker exec -u 0` 继承容器环境，因此 `--ensure-user` 只需 uid/gid 参数。宿主 uid 为 0 时 manage 与 create 拒绝：该约束针对宿主进程，与 rootless 容器内的 UID 0 无关。HOME 初始化等辅助容器使用相同的用户映射。

rootless 下 `--user <宿主uid>` 实际映射到 subuid，workspace 与运行目录对其不可读写，因此改用容器 UID 0。其他方案不可行：Docker 没有挂载级 UID 映射（idmapped bind / keep-id）；对 subuid 授定向 ACL 需要递归修改已有文件权限，且 ro grant 的数据通常不属宿主用户；userns-remap 与 rootless 不能叠加。

## 2. daemon 模式检测

* `docker info` 的 `SecurityOptions` 含 `name=rootless` 即 rootless；结果按进程缓存，无法判定时报错，不按 context 名或宿主 uid 猜测。
* "容器 UID 0 即宿主用户"只在 daemon 属于当前用户时成立：rootless 时当前 Docker 端点（`DOCKER_CONTEXT` 优先于 `DOCKER_HOST`）须为 unix socket 且属主为当前 uid，SSH/TCP 端点或他人的 daemon 拒绝。
* 创建与维护命令遇到检测失败即终止；`status` / `doctor` 只将容器用户项标为未知并保留 Docker 原因，其余检查照常。
* 统一评估比较容器 `Config.User` 与期望用户，daemon 模式改变即需换容器。不为用户模式另设 label。

## 3. passwd 条目与 ensure-user

sudo 要求当前 uid 存在于 `/etc/passwd`。每次 create 后、首个会话前（GPU 驱动恢复的重启后也执行）以 `docker exec -u 0 <container> agentbox-exec --ensure-user <uid> <gid>` 补齐条目：

* gid 已存在时沿用该组，否则新增与用户名同名的组；组名被其他 gid 占用时报错。
* 非 0 uid：uid 已存在且用户名、HOME 均匹配视为幂等；uid 或用户名冲突报错，不取替代名。
* UID 0：将宿主用户名与 HOME 插入 passwd 首行，保留原 `root` 条目。按 uid 查询（`whoami`、`ls -l`、按 passwd 查找 HOME 的 ssh 等）得到宿主用户，按名查询 `root`（sudo、dpkg 的 `root:root`）仍命中原条目。首个 UID 0 条目已是其他名称或 HOME 时拒绝，不改写。
* 同时补齐禁用密码的 shadow 条目：Debian sudo 的 PAM account 检查需要它，即使 sudoers 为 NOPASSWD。
* 创建 HOME 并在属主不符时只改 HOME 目录本身，不递归修改 volume 内容。

条目位于容器可写层，stop/start 保留，换容器后重新补齐。任何 ensure-user 失败都删除刚创建的容器并报错。宿主改名或 HOME 变化经统一评估的 `HOME` 比对判为需换容器。

## 4. 容器内 root 与 sudo

镜像安装 `sudo`，`/etc/sudoers.d/agentbox` 为 `ALL ALL=(ALL:ALL) NOPASSWD: ALL`，默认开启、不提供开关；无 TTY 的 `docker exec` 下同样免密。rootful 主进程是非 root 用户，sudo 得到容器内 root；rootless 主进程已是容器 UID 0，sudo 不增加宿主权限。不把 sudo 限制为个别命令的理由与安全含义见[总览](overview.md#5-安全模型)第 5 节。

workspace 容器 `--cap-drop MKNOD`：容器内即使使用 sudo 也无法创建字符或块设备节点，FIFO 与 Docker 注入的设备不受影响。不设 `--security-opt`，维持 Docker 默认 seccomp 与 AppArmor；不额外创建 user namespace（rootless daemon 自带映射），不支持嵌套 bwrap。

## 5. rootless 下的 Claude bypass

Claude Code 在 euid 0 下拒绝 bypass 类参数，除非环境 `IS_SANDBOX=1`。容器内 `agentbox-exec --` 在 exec 目标 CLI 前，若 euid 为 0 且环境未设置 `IS_SANDBOX`，注入 `1`；已有值（含空串）保留，非 root 不注入。所有 CLI 会话都经该 wrapper。

不写入 Docker 容器环境：`docker commit` 会把容器 env 带入快照镜像，create 只能覆盖不能删除，模式切换后会残留；统一评估也不比较该变量。不使用 profile.d，因为 `docker exec` 不经登录 shell。该开关未文档化，Claude 升级后须复验；失效时会话直接报错，不回退。

## 6. rootless 限制

* 重复 UID 0 令 `pwck`、`useradd` 等账户工具告警；以 `getpwuid(0)->pw_name == "root"` 判断 root 或拒绝以 root 运行的工具（如 PostgreSQL `initdb`、Chromium 默认沙箱）需自行处理。
* 经 sudo/su 切换到其他容器 UID 的进程（如 apt 的 `_apt`）可能在宿主挂载中生成 subuid 属主文件，须由容器内 root 清理。不递归 chown workspace，也不开放全局权限。
* `[[device]]` 的宿主属组在 rootless 下映射到 subgid，容器内可能仍无法访问。
* `network = "proxy"` 不支持：现有拓扑假设 Docker 网络位于宿主 network namespace，rootless 下 bridge 位于 rootlesskit namespace。创建、维护与 `agentbox proxy` 子命令执行前拒绝，`status` / `doctor` 显示不支持且不探测 sidecar/keeper（[网络代理](network-proxy.md#1-定位与平台)第 1 节）。
* `uv = true` 反而只支持 rootless（[工具层](tool-layer.md#10-uv-共享缓存uv--true)第 10 节）。
