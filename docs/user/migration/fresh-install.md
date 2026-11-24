# 全新安装迁移

当前版本不接管不兼容的早期版本留下的容器与宿主状态，也不会删除这些遗留文件。请先自行清理旧安装，再安装当前版本。

遗留的旧格式状态会令会话与 `agentbox exec` 失败，并提示参考本页；这些文件在你删除之前一直留在磁盘上。

## 数据影响

| 位置 | 内容 | 当前版本是否删除 |
|---|---|---|
| managed 容器 | 可写层（`apt`、`/etc`、`/usr/local`） | 否 |
| `agentbox-homes-v1` 卷 | 各 workspace 的 CLI HOME | 否 |
| `agentbox-home-<profile>` 旧共享卷 | 旧版本所有 workspace 共享的 CLI HOME | 否，也不迁移 |
| `~/.config/agentbox` | grant 与 `config.toml` | 否 |
| `~/.local/state/agentbox` | 登记表、运行目录、日志 | 否 |

需要保留 HOME 时先导出：`agentbox export PATH > ws.tar` 导出单个 workspace，`agentbox export --all > all.tar` 导出整卷。

## 清理旧安装

先结束会话，再停止并删除容器：

```sh
docker ps -a --filter label=agentbox.managed=true
docker rm -f $(docker ps -aq --filter label=agentbox.managed=true)
```

宿主状态与 shim（设置过 `XDG_*` 时相应调整）：

```text
~/.local/bin/agentbox
~/.local/lib/agentbox/
~/.local/state/agentbox/          workspaces.json、运行目录、锁、日志
~/.config/agentbox/               config.toml 与 workspace grant
```

命名卷保存 CLI HOME 历史，删除后所有 workspace 的 Claude / Codex / Grok 历史都会丢失：

```sh
docker volume ls --filter label=agentbox.managed=true
# 确认没有容器仍引用这些卷之后：
docker volume rm agentbox-homes-v1
docker volume rm $(docker volume ls -q --filter name=agentbox-home-)
```

镜像：

```sh
docker images 'ghcr.io/*/agentbox-base'
docker images 'ghcr.io/*/agentbox-env'
```

### 旧共享卷

旧版本的 `agentbox-home-<profile>` 共享卷不迁移，新容器不会使用其中的会话历史，也不会自动删除它。需要保留其数据时先自行备份。确认无需旧历史后，按 profile 逐个清理：

```sh
docker ps -a --filter volume=agentbox-home-default
# 先停止并删除上面列出的容器，再确认没有容器引用该卷
docker volume rm agentbox-home-default
```

非 default profile 将命令中的 `default` 换成实际 profile 名。`docker volume rm` 会永久删除该卷内所有 workspace 的历史与状态。不要误删新卷 `agentbox-homes-v1`。

### workspace 代理的清理

如果旧安装使用过代理 workspace，在删除旧状态之前：

1. 停止这些 workspace，并以该安装的 XDG 状态运行 `agentbox proxy stop --force`。这会停止 keeper 并清除网关凭据。先删除状态会丢失 keeper 的控制 socket 与拓扑记录。
2. 停止 `agentbox-proxy` sidecar 后用 `docker rm -v agentbox-proxy` 删除。
3. 删除所有连接到 `agentbox-proxy`、`agentbox-proxy-egress` 网络的容器之后，再删除这两个网络。
4. `abx-proxy` 网桥不存在后，可以删除带 comment `agentbox-proxy-l2-v1` 的 `DOCKER-USER` 规则。

## 安装当前版本

```sh
curl -fsSL https://github.com/KeithCoreDumped/agentbox-releases/releases/latest/download/install.sh | sh
agentbox manage .
```

代理与离线（`--archive`）安装见 [安装](../install.md)。首个 GUI 会话之前建议运行 `agentbox pull` 拉取镜像；也可以在终端中对 `manage` 的 `Create the container now? [y/N]` 回答 y（或运行 `agentbox exec . -- true`），拉取镜像并创建容器。
