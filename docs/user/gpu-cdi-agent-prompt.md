# 用 agent 配置用户态 CDI

本页提供一段可直接交给编码 agent（如 Claude Code、Codex）的 prompt，由 agent 在 GPU 宿主上完成 [用户态 CDI](gpu.md#用户态-cdi) 的配置：从 NVIDIA 官方包解出 `nvidia-ctk`、生成 CDI spec、验证 Docker 能注入 GPU，并设置 Agentbox 的 `[gpu] inject = "cdi"`。全程不需要 root。

用法：在 GPU 宿主上启动 agent，把下面代码块的内容整段粘贴给它。agent 先做只读检查并提交执行计划，你确认一次后它按计划执行到底，最后汇报结果与改动清单。

````markdown
# 任务：为 Agentbox 配置用户态 NVIDIA CDI（无需 root）

## 目标
让本机 Docker 能以 `--device nvidia.com/gpu=all` 把 GPU 交给容器，并把 Agentbox 设为 `[gpu] inject = "cdi"`。整个过程不使用 root：从 NVIDIA 官方包中解出 `nvidia-ctk` 放到用户目录，再用它生成 CDI spec。

## 工作方式
1. 先只做只读检查，然后向用户提交一份完整的执行计划。
2. **用户确认计划之后才动手。** 确认之后按计划一次做完，不再逐步询问。
3. 只有以下两种情况才停下来询问用户：要做计划外的改动；或者遇到阻断，此时说明原因并给出选项。

## 约束
- 不使用 sudo/root，不安装系统包。不修改 Docker daemon 配置、systemd 单元或 `/etc`。
- 不停止、删除或重启已有容器。测试只用 `docker run --rm`。
- 只从 NVIDIA 官方来源下载：github.com/NVIDIA/nvidia-container-toolkit 的 releases，或 https://nvidia.github.io/libnvidia-container/ 。下载物放进单独的新空目录，只解包，不执行包内脚本。
- 不对任何 workspace 执行 `agentbox grant apply`、`agentbox reset` 等改变容器的命令。

## 第一阶段：只读检查
依次收集：
- `uname -m`、`/etc/os-release`
- `cat /proc/driver/nvidia/version`、`nvidia-smi -L`
- `docker version`；`docker info` 里的 `Security Options`（是否 rootless）、`CDI spec directories`、`Discovered Devices`
- 本机是否已有 `nvidia-ctk`、`nvidia-cdi-hook`；CDI 目录里已有哪些文件
- `agentbox` 是否已安装，全局配置里是否已有 `[gpu]` 设置

以下情况直接报告阻断并给出选项，不提交执行计划：
- 没有 NVIDIA 驱动。
- Docker 低于 25，或 `CDI spec directories` 为空（CDI 未启用）。
- daemon 的 CDI 目录都需要 root 才能写（例如只有 `/etc/cdi`）。

如果 `docker info` 已经列出 `nvidia.com/gpu=all`，而且 spec 包含当前驱动版本，就告诉用户 CDI 已经可用，只需要修改 Agentbox 配置。

## 第二阶段：提交计划并等待确认
计划须写明：
- 要下载的包：`nvidia-container-toolkit-base`，写出版本（选 ≥1.17 的较新稳定版）、架构、包格式（deb 或 rpm）和完整 URL。
- 安装位置：默认 `~/.local/bin/nvidia-ctk` 和 `~/.local/bin/nvidia-cdi-hook`。说明这个位置之后不能移动或删除，因为容器每次启动都会执行它。
- spec 输出路径：优先选 HOME 下的 CDI 目录，如 `~/.config/cdi/nvidia.yaml`。如果该路径已有文件，说明会先备份成 `.bak` 再覆盖。
- 会对 Agentbox 全局配置做的修改。
- 会运行的测试容器，默认用 `ubuntu` 镜像。本地没有这个镜像时会拉取。
- 失败时的备选方案：如果容器启动时 hook 执行失败，就改用 `nvidia-cdi-hook` 作为 hook 重新生成 spec。这一步属于计划之内，确认计划即视为同意。

## 第三阶段：执行
1. 下载并解包：deb 用 `dpkg-deb -x <pkg> <dir>`；rpm 用 `rpm2cpio <pkg> | (cd <dir> && cpio -idm)`。
2. 安装：`install -D -m 0755 <dir>/usr/bin/nvidia-ctk ~/.local/bin/nvidia-ctk`，`nvidia-cdi-hook` 同样处理。然后运行 `~/.local/bin/nvidia-ctk --version` 确认能执行。
3. 生成 spec：
   ```sh
   ctk=$HOME/.local/bin/nvidia-ctk
   "$ctk" cdi generate --nvidia-cdi-hook-path "$ctk" --output <CDI目录>/nvidia.yaml
   "$ctk" cdi list --spec-dir <CDI目录>
   ```
4. 验证：
   ```sh
   docker info --format '{{json .DiscoveredDevices}}'   # 应包含 nvidia.com/gpu=all
   docker run --rm --device nvidia.com/gpu=all ubuntu nvidia-smi -L
   ```
   如果第二条因 hook 失败而报错，改用 `--nvidia-cdi-hook-path $HOME/.local/bin/nvidia-cdi-hook` 重新生成 spec 再验证。两种方式都失败时停止，向用户报告错误原文。
5. Agentbox：在全局 `config.toml`（`agentbox config edit`，或直接编辑它对应的文件）中设置
   ```toml
   [gpu]
   inject = "cdi"
   ```
   然后运行 `agentbox config check` 和 `agentbox doctor`。
   - doctor 中与 GPU 无关的问题（如 PATH 提示）只列出，不处理。
   - 如果某个 workspace 之前因 CDI 未配置而创建失败，doctor 会报告未完成的创建操作并建议恢复命令。只把建议的命令转告用户，不要执行。

## 最终汇报
- 结果：成功或失败。失败时说明卡在哪一步，附错误原文。
- 改动清单：下载目录、安装的文件、spec 路径、备份文件、修改的配置，方便用户回滚。
- 实际生效的 hook 方式：`nvidia-ctk` 或 `nvidia-cdi-hook`。
- `agentbox doctor` 中 GPU 相关的输出，以及 doctor 建议、但需要用户自行决定的恢复命令。
- 告诉用户后续要做的事：
  - 已有的 GPU workspace 需要在各自目录运行 `agentbox grant apply .`，才会改用 CDI。
  - **每次宿主驱动升级后，重新运行第 3 步的 `generate` 命令**（用实际生效的 hook 路径）。否则 Agentbox 会判定 spec 过期，拒绝启动容器。
````

## 说明

* 已在 rootless Docker 宿主上用 `nvidia-container-toolkit-base` 1.20.1 验证：`--nvidia-cdi-hook-path` 指向 `nvidia-ctk` 即可生效，不需要备选的 `nvidia-cdi-hook`。
* agent 不会对 workspace 执行 `grant apply` 或 `reset`。配置完成后，已有 GPU workspace 按 [注入方式](gpu.md#注入方式全局配置-gpu-inject) 运行 `agentbox grant apply .`；此前因 CDI 未就绪而创建失败的 workspace，按 `agentbox doctor` 的提示恢复。
