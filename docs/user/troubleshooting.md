# 故障排查

## 先看什么

1. `agentbox status [PATH]`：可用性、待处理项和下一步命令；`--details` 展开版本、挂载、HOME、GPU、CUDA Toolkit 等。
2. `agentbox doctor`：只读检查全局环境和全部 managed workspace，诊断过程不启动容器。CLI 更新后建议手动运行一次。每项结果分为四级，只有出现 `fail` 时退出码为 1：
   * `fail`：已阻断使用，且不会自行恢复，须按提示处理。
   * `warn`：功能降级或需要处理，但当前仍可使用。
   * `info`：下一次 managed 会话或 `agentbox exec` 会自动修复的状态（如容器已停止、隧道未运行），或可选、仅供参考的信息。
   * `ok`：检查通过。
3. `agentbox logs --last`：最近一次调用；`agentbox logs <exec-id>` 查看详情；`agentbox logs -f` 跟随 GUI 等后台调用；`agentbox logs --proxy` 查看代理日志。

## 退出码

真实 CLI 正常启动后返回的非零退出码原样转发。Agentbox 自身的错误使用 90–99，并以 `Agentbox:` 前缀输出到 stderr：

| 退出码 | 含义 |
|---|---|
| 90 | 未实现或用法错误 |
| 91 | 递归护栏触发 |
| 92 | 容器准备或 Docker 错误（含代理准备失败） |
| 93 | 宿主状态文件错误（如 `workspaces.json`） |
| 94 | 显式要求 managed，但当前目录不在 managed workspace 内 |
| 95 | 配置错误：`config.toml`、workspace grant、宿主 CLI settings（Claude / Agy）不可读或无效、`agy` 宿主 OAuth 凭证缺失或不受支持，或必需的附属文件缺失 |

* 退出码 95 时按提示运行 `agentbox config check`、`agentbox grant check .` 或 `agentbox status --details`，修正后重试。
* 在 CLI 启动前中断（如 macOS 上工具下载时按 Ctrl-C）不算错误，按 shell 惯例返回 130。
* 管理命令在没有终端又没带 `--yes` 时退出 2，并在 stderr 列出将要执行的动作。

## 常见情况

| 现象 | 处理 |
|---|---|
| GUI 首个会话超时 | 首次创建容器时在拉取镜像。先运行 `agentbox pull`，或运行 `agentbox exec . -- true` |
| 会话提示容器不存在 | 容器在 Agentbox 之外被删除，运行 `agentbox reset` |
| 维护命令（grant apply、upgrade、reset）中途失败 | 旧容器保留；`agentbox status` 显示阶段、原因和恢复命令，重试同一维护命令即可续做 |
| 保存可写层时提示 `requires ... of temporary host space` | `~/.local/state/agentbox` 所在磁盘空间不足，清理后重试；也可先在容器内清理 `/tmp` |
| 旧版本中断替换后，宿主临时目录残留 `agentbox-flatten-*` | 旧版本 CLI 的压平临时文件，确认没有正在运行的维护命令后手动删除 |
| managed 调用因 helper / 附属文件协议版本被阻断（退出码 92，如升级至支持 `agy` 的协议 6） | 运行 `agentbox pull` 后执行 `agentbox upgrade` 更新容器 helper |
| `agy` 以退出码 95 失败（未登录 / 凭证不可用 / 不支持的账号类型） | 在宿主完成个人 Google 账号的 `agy` 登录，或改用 `GEMINI_API_KEY`；企业/WIF/ADC/轮换 refresh token 账号不支持 OAuth 透传；Linux 使用 Secret Service 时确认已安装 `secret-tool`（或改用文件存储），可运行 `agentbox doctor` 核查 |
| `agy` 以退出码 95 失败并提示 `GEMINI_API_KEY is withheld by the credential gateway` | 凭据网关不接入 `agy`，开启时不转发 `GEMINI_API_KEY`；取消该变量改用宿主 OAuth 登录，或关闭 `[proxy.gateway]` |
| 会话提示 `agy-settings-skipped` | 调用命令自带 `--settings`，Agentbox 整份让位，未注入宿主投影、审批默认与 `api-key` 模式的 `modelProvider` |
| 会话提示 `agy-arg-unsupported` | 调用含容器内不可用的 `agy` 模式（`remote-control`、`mic-serve`、`--remote-control`、`--remote-agent`），仅提示不拦截；`agy acp` 可正常在容器内使用 |
| 宿主 CUDA Toolkit、uv 托管 Python 目录或 conda prefix 变化 | 按 status/doctor 提示运行 `agentbox grant apply` |
| 登录 shell（`bash -lc`）找不到工具 | 旧容器缺少镜像文件，见 [GPU](gpu.md#旧容器缺少镜像文件) |
| Codex 恢复的旧会话找不到工具 | 开启新会话；仍不行时删除 `~/.codex/shell_snapshots/` 下的旧快照 |
| 宿主驱动升级后 GPU 不可用 | 结束活动会话，`agentbox stop` 后重新开始会话 |
| 容器内 uv 报缓存目录不存在 | 见 [Python](python.md#清理私有层) |
| `uv venv` / `uv sync` 因目录只读失败 | 先运行 `uv python install <版本>`，见 [Python](python.md#在容器内安装解释器) |
| 代理 workspace 断网或拒绝新会话 | `agentbox proxy status` 查看；配置改过时运行 `agentbox config apply` |
| 会话或 `agentbox exec` 提示旧格式状态不受支持 | 见 [全新安装迁移](migration/fresh-install.md) |
| 路径已移动或删除，无法 unmanage | 用 `agentbox unmanage --id <ID 前缀>` |
| `grant apply` 改 `mac_address` 时提示 `the MAC address change needs a new container` | Docker endpoint 不是本地 unix socket（`tcp://`、`ssh://` context），或守护进程 API 低于 1.54、重连后读回的 MAC 不符；`grant apply` 改为保存可写层后换容器，新容器直接带新 MAC。换用本地 socket 的 context 或升级 Docker 后可原地切换 |
| `grant apply` 提示 `the previous MAC address was restored` | 重连网络失败，已按原 MAC 重连恢复，容器不变；排查 Docker 报错后重试 |
| `grant apply` 提示 `restoring the previous MAC address also failed`，或 `list` 标 `network-detached` | 容器未连上网络（会话可用但无网络），重跑 `agentbox grant apply` 重新连接 |
| `mac_address ... is already used by container` / `is also declared in` | 另一个 workspace 已使用或声明同一 MAC；为每个 workspace 设不同的地址，`agentbox doctor` 列出重复的 grant 文件 |

## 重启与重建

* 重启容器：`agentbox stop` 后开始任意会话，或 `agentbox exec . -- true`。
* 以当前镜像和 grant 重建容器，放弃可写层但保留 HOME、workspace 与 grant：`agentbox reset .`。
* `grant apply`、`upgrade`、`reset` 成功后都删除旧容器，不保留旧代，也没有回滚。需要保留数据时先 `agentbox export`，见 [使用](usage.md#备份与恢复)。

## Loopback 代理隧道

`agentbox status` 显示 `proxy tunnel` 的 up/down/none 与容器端口。
`agentbox doctor` 仅按变量名报告宿主代理 TCP 可达性，以及运行容器的隧道异常。
准备失败以 92 结束，不静默直连；检查宿主代理并再次运行会话或 `agentbox exec`。
登记上限为 8，达到上限以 95 结束，执行 `agentbox stop` 后重试。

旧镜像显示 `dropped-proxy` 时执行 `agentbox upgrade`。需要必需附属文件的会话
可能因协议 6/7 不一致返回 92，升级环境后重试。

Linux 上 reaper 经 setsid 脱离进程组，但仍在原 cgroup；systemd 服务停止、
logind 的 KillUserProcesses 可能结束隧道。下一次会话会恢复，期间后台请求会失败。
容器外部 restart 后 reaper 会退避重建。隧道诊断在 run 目录的 `tunnel.log`，
1 MiB 轮转一份，不含代理 URL、用户名和密码。

隧道的全部连接共用一条 `docker exec` 标准输入输出，吞吐低于宿主直连；
大流量下载变慢属于该限制。

## SSH 桥

容器内 `ssh <name>` 失败时，stderr 是一行带处理人的提示；需要用户处理的事项会让 agent 停止重试。在宿主运行 `agentbox remote check <name>` 查看详细原因：

* `ssh authentication or connection failed`：在宿主运行 `ssh <host> true`，确认免交互登录且已接受 host key（桥以 `BatchMode=yes` 运行，不会提示）。
* 找不到远端 agentbox 或版本不兼容：在远端安装或升级 agentbox，或在 `[[ssh]]` 中设置 `agentbox`。
* 远端 workspace 需要 upgrade 或正在维护：在远端处理；维护被长驻桥会话阻塞时，可用 `agentbox remote disconnect` 结束会话。
* `ssh bridge is not running in this container`：开始一次会话或运行 `agentbox exec . -- true`，隧道会恢复。
* 名字不在 grant 中：连接返回 not authorized；容器内名单可能短暂过期，下一次会话或 `grant apply` 后刷新。

宿主侧 ssh 的 stderr 记录在该容器 run 目录的 `ssh-bridge.log`（1 MiB 轮转）。
