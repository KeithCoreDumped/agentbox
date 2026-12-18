# rootless Docker 与 NVIDIA GPU

## rootless Docker

Agentbox 支持本机自有的 rootless Docker daemon，从 Docker 的 `SecurityOptions` 检测模式。

* rootless 端点须为当前用户拥有的 unix socket，不支持 SSH/TCP 端点或他人的 rootless daemon。宿主以 root 运行 Agentbox 仍被拒绝。
* 容器用户为 `0:0`，映射到宿主用户；workspace、grant、运行目录与 HOME 辅助操作沿用相同路径，宿主上的新文件归当前用户所有。
* CLI 用户名和 HOME 仍为宿主值。helper 在 euid 为 0 且未设置 `IS_SANDBOX` 时注入 `IS_SANDBOX=1`，供 Claude bypass 模式使用。这依赖 Claude 未文档化的开关，Claude 升级后可能失效。
* 重复的 UID 0 条目会令部分账户工具告警，拒绝 root 运行的工具需自行配置。
* 在容器内通过 sudo/su 切换到其他 UID 可能生成 subuid 属主的文件，须在容器内以 root 清理，不要递归修改 workspace 权限。
* rootless 不支持 `network = "proxy"`。
* 容器 helper 须与 CLI 匹配；仅升级宿主 CLI 不会更新容器 helper，按提示运行 `agentbox upgrade`。

## 启用 GPU

宿主须先安装 NVIDIA 驱动。在 workspace grant（`agentbox grant edit .`）中，所有 TOML 表之前加入：

```toml
workspace = "/home/user/project"
gpu = true
```

### 注入方式（全局配置 `[gpu] inject`）

GPU 如何注入容器取决于宿主，在全局 `config.toml`（`agentbox config edit`）中为本机所有 GPU workspace 统一设置：

| `inject` | 注入方式 | 宿主要求 |
|---|---|---|
| `"toolkit"`（默认，可不写） | `--gpus all` | 已安装并配置 NVIDIA Container Toolkit；rootless 还须完成 Toolkit 的 rootless 配置（如 `no-cgroups`） |
| `"cdi"` | `--device nvidia.com/gpu=all` | Docker 已启用 CDI（25 起支持，28 起默认开启），daemon 的 CDI 目录中有 NVIDIA spec |

```toml
[gpu]
inject = "cdi"
```

* 已有 GPU 容器保持创建时的注入方式。修改 `inject` 后，`status` 与 `doctor` 提示这些 workspace 需要换容器，在每个 workspace 运行 `agentbox grant apply .` 生效。
* Agentbox 不安装、不修改上述宿主组件，也不生成 CDI spec。使用默认的 Toolkit 时若 daemon 缺少 Toolkit，容器启动失败，报错会提示安装 Toolkit 或改用 `inject = "cdi"`；doctor 在宿主找不到 Toolkit hook 时也会警告。

### 用户态 CDI

适合无法以 root 安装 Toolkit 的宿主（例如共享服务器上的 rootless Docker）。只需要 `nvidia-ctk` 单个可执行文件，可从 NVIDIA 官方包中解出，放在固定路径：

```sh
ctk=$HOME/.local/bin/nvidia-ctk    # nvidia-ctk 的绝对路径
"$ctk" cdi generate --nvidia-cdi-hook-path "$ctk" --output ~/.config/cdi/nvidia.yaml
```

然后在全局配置中设置 `[gpu] inject = "cdi"`。也可以把 [配置 prompt](gpu-cdi-agent-prompt.md) 交给编码 agent，由它下载 `nvidia-ctk`、生成 spec 并完成验证。

* 输出目录须是 daemon 的 CDI 搜索目录之一（`docker info` 的 `CDI spec directories`）。较新的 rootless daemon 默认包含 `~/.config/cdi`；rootful daemon 使用 `/etc/cdi`，需要 root 写入。
* 容器启动时会以 hook 方式运行 spec 中记录的 `nvidia-ctk`，生成后不要移动或删除它。
* 宿主驱动升级后须重新生成 spec。Agentbox 在创建、启动和驱动变化自动重启前检查 spec：daemon 未启用 CDI、没有 `nvidia.com/gpu=all`，或 spec 不含当前驱动版本时报错并给出生成命令，不重启仍在运行的容器。
* 详见 NVIDIA 文档 [Support for Container Device Interface](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/cdi-support.html)。

### 授权范围

运行 `agentbox grant apply .` 后新容器获得全部 NVIDIA GPU：

* GPU 与其他任务共享，不独占，不提供显存或算力配额。省略或 `false` 不请求 GPU。
* GPU 开关在创建容器时生效，编辑文件不会立即撤销旧容器的权限；grant apply 失败时旧容器保留原有 GPU 请求，成功后旧容器被删除，不保留旧代。
* NVIDIA 设备不能经 `[[device]]` 单独授予。
* 不要求 CUDA 基础镜像；CUDA runtime 与框架由项目或派生镜像提供，编译用的 CUDA Toolkit 见下文。
* 若已有失败的环境升级操作，关闭 GPU 不会取消或绕过它；先用 `agentbox status --details` 查看阶段，恢复原升级所需条件后重试，勿手工删除状态来跳过迁移。

任务可用 `CUDA_VISIBLE_DEVICES=0` 自行选卡，它不缩小容器授权；Agentbox 不自动转发宿主同名变量。容器保持独立 PID namespace，不挂载宿主 `/proc` 或 Docker socket；NVML 仍可能返回外部 GPU 进程信息，不要把这些外部 PID 作为容器内信号目标。

## 共享内存 `shm_size`

GPU 新容器默认使用 2 GiB 私有共享内存。grant 顶层（所有表之前）可设置：

```toml
shm_size = "4g"
```

* 该键与 GPU 开关无关；只接受正整数加小写 `m` / `g`，按二进制单位换算，至少 `64m`，Linux 上不能超过宿主 `/proc/meminfo` 的 `MemTotal`。非 Linux 只检查格式与下限。
* 未设置且未启用 GPU 时沿用 Docker daemon 默认值。
* 修改或删除该键后运行 `agentbox grant apply .`，换容器生效并保留可写层。

共享内存上限按实际使用消耗宿主 RAM，不预留内存，与 GPU 显存独立；2 GiB 不保证覆盖所有模型或并发规模。Agentbox 不支持宿主 IPC，grant 拒绝挂载 `/dev/shm`（与其他 `/dev` 路径相同）。旧容器不会自动迁移，stop/start 也不会改变容量。doctor 报告容量或 IPC 不符时，可显式设置 `shm_size` 后运行 `agentbox grant apply .`，或运行 `agentbox reset .` 放弃可写层。

## CUDA Toolkit

`gpu = true` 时（任一注入方式），新容器自动只读挂载宿主默认 CUDA Toolkit：

* `/usr/local/cuda` 解析后的真实目录（须含 `bin/nvcc`）同时挂到容器内相同路径和 `/usr/local/cuda`，设置 `CUDA_HOME=/usr/local/cuda`，并把 `/usr/local/cuda/bin` 追加到 PATH 末尾（登录 shell 经 `/etc/profile.d/agentbox.sh` 同样处理）。
* 库搜索路径经镜像的 `/etc/ld.so.conf.d/zz-agentbox-cuda.conf` 在创建容器时运行一次 `ldconfig`，不设置 `LD_LIBRARY_PATH`。因此 torch wheel 经 RUNPATH 引用的 `nvidia/*` 库优先于 Toolkit 库，与宿主经 `LD_LIBRARY_PATH` 的顺序不同；需要相同顺序时自行设置。
* 宿主有多个 Toolkit 时，可在 grant 顶层用 `cuda = "/usr/local/cuda-13.2"` 指定真实目录（不能是软链接）；该键要求 `gpu = true`、仅 Linux，修改后运行 `agentbox grant apply .`。
* 宿主没有 Toolkit 时不挂载，`gpu = true` 只提供设备与驱动库，不含编译环境。

Agentbox 不检查 Toolkit 与驱动、torch 或项目依赖的版本兼容性。编译器使用镜像 gcc，不透传宿主 gcc；不支持发行版 `nvidia-cuda-toolkit` 包（文件散装在 `/usr/bin` 等目录），也不透传 cuDNN、NCCL 等系统目录中的开发文件。

挂载的 Toolkit 记录在容器 label `agentbox.cuda` 中：

* 宿主切换默认版本、新装或删除 Toolkit 后，`status` 与 `doctor` 提示 `agentbox grant apply`，保存可写层后换容器，按宿主当前默认重新挂载。较早创建、没有该 label 的 GPU 容器在宿主有 Toolkit 时同样提示；这类容器换容器后获得挂载与环境，但仍缺少镜像文件，见下文。
* 宿主在同一目录内原地升级补丁版本时挂载立即反映新文件，不提示换容器；正在进行的编译可能读到新旧混杂的文件。
* label 记录的目录被删除后容器无法启动，managed 调用前报错，运行 `agentbox grant apply` 换容器。旧容器不会被启动，`/tmp` 随其他改动一起保存；同时加入的新挂载因无法检查遮挡，会标为 `not checked` 列出并确认。
* `status --details` 与 `doctor` 显示挂载的 Toolkit 路径与 `nvcc --version`、宿主当前默认及两者是否一致。

## 驱动变化与诊断

GPU 容器每次启动记录宿主驱动版本。会话前发现驱动版本变化时（CDI 须先重新生成 spec），空闲容器自动重启，有活动会话则要求先结束会话；也可手动 `agentbox stop` 后开始任意会话或运行 `agentbox exec . -- true`。无记录或读不到宿主驱动版本时不自动重启。

`status --details` 和 `doctor` 只读报告期望与实际的 GPU 请求及驱动记录，不执行 `nvidia-smi` 或 CUDA 计算。若默认 runtime 为 NVIDIA 或镜像设置了 `NVIDIA_VISIBLE_DEVICES`，即使 `gpu = false` 仍可能暴露 GPU，doctor 会警告。

## 旧容器缺少镜像文件

`/etc/profile.d/agentbox.sh`（登录 shell 的工具层 PATH 与 CUDA 环境）与 `/etc/ld.so.conf.d/zz-agentbox-cuda.conf`（CUDA 库搜索路径）只存在于用新镜像创建的容器中。同一 epoch 内的 `agentbox upgrade` 在原容器中执行环境迁移，会交付这两个文件；`grant apply`（含重新挂载 Toolkit）保存的是旧容器的可写层，本身不会带来这两个文件。doctor 检查运行中的容器，缺失时警告并提示 `agentbox upgrade`。其他选择：

* `agentbox reset .`：以当前镜像新建容器，放弃旧可写层（容器内自行安装的软件丢失），经确认后执行，HOME、workspace 与 grant 保留。
* 跨 epoch 或 unversioned 镜像改变时，`agentbox upgrade` 同样以新镜像创建容器，HOME 保留。
* 需要保留可写层时，自行以 root 在容器内写入这两个文件。`/etc/profile.d/agentbox.sh` 的内容：

  ```sh
  case ":${PATH}:" in
    *:/run/agentbox/ro/tools/bin:*) ;;
    *) PATH="/run/agentbox/ro/tools/bin${PATH:+:${PATH}}" ;;
  esac
  if [ -d /usr/local/cuda/bin ]; then
    case ":${PATH}:" in
      *:/usr/local/cuda/bin:*) ;;
      *) PATH="${PATH:+${PATH}:}/usr/local/cuda/bin" ;;
    esac
    if [ -z "${CUDA_HOME:-}" ]; then
      CUDA_HOME=/usr/local/cuda
      export CUDA_HOME
    fi
  fi
  export PATH
  ```

  GPU 容器另写入 `/etc/ld.so.conf.d/zz-agentbox-cuda.conf`，内容为一行 `/usr/local/cuda/lib64`，然后运行 `docker exec -u 0 <容器> ldconfig`。Agentbox 不管理这样写入的文件。

处理后 Codex 需开启新会话，见 [配置](configuration.md#登录-shell-的-path) 中关于 shell 快照的说明。
