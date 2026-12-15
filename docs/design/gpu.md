# GPU、共享内存与 CUDA Toolkit

grant 顶层 `gpu = true` 向容器透传全部 NVIDIA GPU，并附带共享内存默认值与宿主 CUDA Toolkit 只读挂载。对外约定与配置方法见[用户文档](../user/gpu.md)；本文记录机制与不变量。

## 1. 授权语义

* `gpu` 为顶层布尔值，省略与 `false` 等价；仅 Linux 宿主接受 `true`（按宿主 GOOS 保守拒绝，不判断 daemon 能力）。可与 rootful proxy 同用。字符串 `"toolkit"` / `"cdi"` 报错并指向全局配置。
* 注入方式是宿主属性，由全局 `config.toml` 的 `[gpu] inject` 统一选择（默认 `"toolkit"`），grant 只表达授权。toolkit 在 `docker create` 追加 `--gpus all`，授予容器启动时 NVIDIA runtime 暴露的全部 GPU；cdi 追加 `--device nvidia.com/gpu=all`，由 daemon 按 CDI spec 在启动时注入设备、驱动库与 hook，面向无法以 root 安装 Toolkit 的宿主（spec 可由用户态 `nvidia-ctk` 生成到 daemon 的用户 CDI 目录）。
* grant 加载时只读取 config 的 `[gpu]` 段（与其他配置键的错误无关），结果记入内存中的 grant，不进 digest：摘要对两种方式都是 `gpu all`。注入方式变化由实际请求与期望不符判定（第 2 节），提示在各 workspace `grant apply`；`config edit` 修改该键时同样提示。不逐卡记录 ID，不为硬件集合变化换容器，不保证热插拔即时生效。不设置 `NVIDIA_DRIVER_CAPABILITIES`（沿用 Toolkit 默认 `compute,utility`）或 `CUDA_VISIBLE_DEVICES`，也不转发宿主同名变量，避免宿主环境隐式限制 managed 任务。HOME 初始化等辅助容器不继承授权。
* 创建前只读预检宿主驱动：存在 `/proc/driver/nvidia/version` 或 WSL2 的 `/dev/dxg` 即通过。dockerd 是否注册了 nvidia 设备驱动无法从 `docker info` 得知，toolkit 缺失由 Docker 自身的启动错误报告；该错误（`could not select device driver`）被补充安装 Toolkit 或改用 cdi 的提示。doctor 在宿主 PATH 与 `/usr/bin`、`/usr/local/bin` 都找不到 `nvidia-container-runtime-hook` / `nvidia-cdi-hook` 时警告；宿主 PATH 只是 dockerd PATH 的近似，因此只警告不阻断。
* cdi 另行预检（创建、换容器保存可写层前、驱动变化重启前，以及启动失败时补充原因）：`docker info` 的 `CDISpecDirs` 为空即 CDI 未启用；daemon 报告 `DiscoveredDevices`（Docker 28+）时以其是否含 `nvidia.com/gpu=all` 为准，否则以 spec 目录顶层可读的 `.json`/`.yaml`/`.yml` 中是否有 `nvidia.com/gpu` kind 为准；读得到宿主驱动版本且有可读 spec 时，至少一个 spec 须包含该版本号（spec 按版本号记录驱动库路径），否则判为过期。报错附生成命令与 NVIDIA 文档链接，输出目录依次优先 HOME 下、`/run/user/` 下、第一个 CDI 目录。
* Agentbox 不安装驱动或 Toolkit、不修改 daemon、不生成 CDI spec（spec 中的 hook 路径绑定用户的 `nvidia-ctk` 位置，由用户维护），也不扩大到 `--privileged`。
* GPU 为共享资源：不独占、不调度、不提供显存或算力配额，资源竞争可能影响其他任务。任务可用 `CUDA_VISIBLE_DEVICES` 选卡，不改变授权；逻辑编号可能与宿主不同，精确对应须查 UUID。
* 进程隔离：保持独立 PID namespace，不使用宿主 PID namespace，不挂载宿主 `/proc` 或 Docker socket，不为 GPU 查询增加特权、capability 或宿主进程视图。NVML / `nvidia-smi` 仍可能返回外部 GPU 进程的 PID、名称与占用，接受该残留，不拦截或伪装输出；外部 PID 可能与容器内 PID 重合，不能作为信号目标。
* 不要求 CUDA 专用基础镜像。CUDA runtime、cuDNN、框架由项目环境或派生镜像提供；编译用的 Toolkit 来自宿主透传（第 4 节）。

**不经 `[[device]]` 授予**：驱动用户态库（`libcuda`、`libnvidia-ml`）与 `nvidia-smi` 须与宿主内核模块版本一致，由 Toolkit hook 从宿主注入；同路径挂载整个库目录会遮蔽镜像自带库，逐文件挂载随驱动升级失效，装入镜像会把镜像绑定到宿主驱动版本。`/dev/nvidia-uvm` 等节点可能在模块加载后才出现，grant 校验时不存在；逐卡列举也与"不记录卡号"冲突。因此 `[[device]]` 拒绝 NVIDIA 节点（[grant](grants.md#3-设备规则)第 3 节）。

## 2. 实际请求与变更

实际状态从 inspect 的 `HostConfig.DeviceRequests` 判定，不只信任 grant label；期望状态由 grant 的 `gpu` 与全局 `[gpu] inject` 共同决定（全部或 CDI）：

| 状态 | 条件 |
|---|---|
| 关闭 | 无请求（null 或空数组） |
| 全部 | 恰好一条：`Count == -1`，无 DeviceIDs 与 Options，Driver 为空或 `nvidia`，Capabilities 任一组含 `gpu` |
| CDI | 恰好一条：Driver 为 `cdi`，`Count == 0`，DeviceIDs 恰为 `nvidia.com/gpu=all`，无 Options 与 Capabilities（CLI 把 CDI 名称的 `--device` 记为此形态） |
| 不匹配 | 其他情况；Agentbox 不生成其他形态，视为漂移 |
| 未知 | inspect 失败或缺少 HostConfig；明确报告，不阻止维护在执行时自行检查 |

* 摘要只在启用时追加 `gpu all` 记录。开关变化、全局注入方式变化或实际请求与期望不符时须 `agentbox grant apply` 换容器，stop/start 不能改变请求，不要求拉取基础镜像。候选容器除 digest 与 bind mounts 外也须核对实际请求。
* 编辑 grant 不会立即撤销旧容器的 GPU；grant apply 失败时旧容器保留原请求，重跑续做。关闭 GPU 不会取消未完成的环境升级 journal，也不绕过其恢复要求。
* `--gpus` 的驱动选择与 NVIDIA hook 在启动时执行，缺少 Toolkit 时 create 成功而 start 失败。新建或候选容器启动失败即删除，保留旧容器的原有状态与 Docker 原因，提示配置 Toolkit 或关闭 GPU 后 `grant apply`；不回退到无 GPU 容器。

**快照占位清理**：Toolkit 为 bind mount 在 rootfs 创建的空目标（`/usr/bin/nvidia-*`、驱动库、`/usr/lib/firmware/nvidia/<版本>/*.bin`）及指向它们的库软链会被 `docker commit` 带入快照；关闭 GPU 后它们使 `nvidia-smi` 报 `exec format error`、加载 libcuda 报 `file too short`，而非干净的"找不到"。保存可写层后的新容器完成 ensure-user 后，以容器 root 删除这些 0 字节文件、无非空目标的 `libcuda*` / `libnvidia-*` 软链及清空的固件目录，有删除时运行 `ldconfig`。真实或正在挂载的文件不为空，因此 GPU 开启的新容器同样适用，也清掉驱动升级后遗留的旧版本空目标；用户自建的同名空文件同样会被删除。清理失败只警告：残留不授予 GPU 访问。全新创建与 reset 不经快照，不执行清理。

## 3. 驱动变化恢复

运行中的容器持有启动时注入的驱动库，宿主更换内核模块后可能报 `Driver/library version mismatch`。stop/start 重新执行 NVIDIA 注入，按宿主当前驱动挂载库与设备节点，无需换容器。cdi 按 spec 注入，spec 须先由用户重新生成：驱动变化需要重启时先检查 spec，过期则拒绝并提示重新生成，不停止仍在运行的容器。

* GPU 容器（全部或 CDI）每次启动成功后把宿主 `/proc/driver/nvidia/version` 首行原子写入 run 目录的 `gpu-driver`；读取失败时删除旧记录。
* 进入会话前，对实际请求为全部或 CDI 且运行中的容器比对记录与宿主当前版本。不一致时在 provisioning 锁内检查活动会话：空闲则 stop/start（重写元数据、ensure-user、reaper、代理恢复）并更新记录；有会话则拒绝进入并提示结束会话后重试，不终止任务。
* 无记录或读不到宿主版本时不重启，由 CUDA 自身报错，不阻止非 GPU 用途。重启后仍失败（通常是宿主驱动未完成更新）按宿主问题报告，不循环重试，不回退无 GPU。手动 stop/start 同样更新记录。

若某次驱动升级后重启仍沿用旧库，恢复方式须改为换容器。

## 4. 共享内存

Docker 默认 `/dev/shm` 为 64 MiB，不足以支撑 PyTorch DataLoader 多 worker、vLLM 多进程张量并行等。容量是 create 参数：stop/start 不变，`docker update` 不支持，容器内 remount 需要 `CAP_SYS_ADMIN`，因此只能换容器。

| grant | create 行为 |
|---|---|
| 设置 `shm_size` | `--shm-size=<字节数>`，与 GPU 开关无关 |
| 未设置，启用 `gpu` | `--shm-size=2147483648`（2 GiB） |
| 其他 | 不传，沿用 daemon 默认 |

* `shm_size` 解析为字节数后统一用于创建参数、digest、校验与诊断；只在显式设置时追加 `shm <字节数>` 摘要记录。Linux 上限为宿主 `MemTotal`；非 Linux 的 Docker 在虚拟机中，宿主内存不代表 daemon 可用内存，只检查格式与下限。
* 容量是 tmpfs 上限，按实际写入消耗宿主内存，不预留，容器停止时释放。Agentbox 默认不设 `--memory`，该上限是限制共享内存占用的唯一措施，因此 GPU 默认值不继续调高。
* 保持私有 IPC：不传 `--ipc`，不使用宿主 IPC，grant 拒绝挂载 `/dev/shm`。共享宿主 shm 能得到的容量同样可经提高私有上限获得，却会让容器读写、删除宿主同一用户（rootful 下所有用户）的 POSIX 共享内存与信号量，且退出后残留；所有会话经 `docker exec` 已共享同一容器的 IPC namespace，不需要跨容器交换。
* 存在生效容量时，候选容器须满足 `ShmSize` 相等且 `IpcMode` 为 `private` 或 `shareable`（后者只允许有 Docker 权限者以 `--ipc container:` 加入，与 private 对 Agentbox 无差别；`host`、`container:<id>`、`none` 不符合）。不符合的候选被删除并清空记录的候选 ID，使重试重新创建，不发布不符合的候选。
* 统一评估不因共享内存不一致要求换容器；status 显示实际容量、IPC 模式与生效容量，doctor 在不符或 HostConfig 缺失时警告，提示显式设置 `shm_size` 后 `grant apply` 或 `reset`。非 GPU 且未设置时只显示数值。容器经其他途径挂载了 `/dev/shm` 时，Docker 不再创建自有 tmpfs，inspect 仍显示 `ShmSize` 与 `private`，由诊断单独警告。

## 5. CUDA Toolkit

启用 `gpu` 只提供设备与驱动库，不含编译环境。JIT 编译、CMake FindCUDAToolkit、多数 setup.py 默认依赖 `/usr/local/cuda`，因此创建时只读透传宿主 Toolkit。不放入工具层：Toolkit 属 root 无法硬链接，整份复制过大，直接挂载即与宿主一致。

* **选择**：未设置 `cuda` 时取宿主 `/usr/local/cuda` 解析后的真实目录，须含 `bin/nvcc`，不满足时不挂载并由诊断说明原因；显式 `cuda` 须为含 `bin/nvcc` 的 canonical 目录（非软链接），要求启用 `gpu`、仅 Linux，否则解析报错。Toolkit 目录还须满足挂载源规则，且不与 workspace、HOME、grant 挂载重叠、不是 `/usr/local/cuda` 的祖先。不读取宿主 shell 的 `CUDA_HOME`，不扫描 `/usr/local/cuda-*`，不检查与驱动、torch 或项目的版本兼容性。发行版 `nvidia-cuda-toolkit` 包散装在 `/usr/bin` 等目录，没有可挂载的 Toolkit 目录，不支持；cuDNN、NCCL 等系统目录中的开发文件不透传。
* **挂载与环境**：选中目录只读挂载到容器内相同路径（构建缓存中记录的路径与宿主一致）与 `/usr/local/cuda`（目录本身就是 `/usr/local/cuda` 时只挂一次）。不在可写层创建软链接，避免快照继承过期链接。设置 `CUDA_HOME=/usr/local/cuda`，把 `/usr/local/cuda/bin` 追加到 PATH 末尾以免遮蔽其他命令；登录 shell 经镜像 profile.d 脚本同样处理。无 Toolkit 时以裸 `--env CUDA_HOME` 清除快照继承的值。
* **库搜索路径**：镜像放置 `/etc/ld.so.conf.d/zz-agentbox-cuda.conf`（`/usr/local/cuda/lib64`），create 后紧接 ensure-user 以 root 运行一次 `ldconfig`，失败只警告。缓存位于可写层，库路径固定，切换 Toolkit 必然换容器，因此不在每次启动时执行。不设置 `LD_LIBRARY_PATH`：torch wheel 经 RUNPATH 引用的 `nvidia/*` 库因此优先于 Toolkit 库，与宿主经 `LD_LIBRARY_PATH` 的顺序不同，用户需要时自行设置。
* **编译器**：使用镜像 gcc，不透传宿主 gcc、binutils 或系统头文件，不设置 `NVCC_CCBIN`。
* **记录与变化**：生效目录记录在 label `agentbox.cuda`（未挂载时写空值），不进 digest；显式 `cuda` 键进 digest（`cuda <路径>`）。此后挂载校验与诊断只用 label：候选须带只读且与 label 一致的挂载。宿主切换默认版本、新装或删除 Toolkit 时 digest 不变，status/doctor 比较 label 与宿主当前默认并提示 `agentbox grant apply`；没有该 label 的旧 GPU 容器在宿主有 Toolkit 时同样提示。同一目录内原地升级补丁版本时挂载立即反映新文件，不提示；进行中的编译可能读到新旧混杂的文件。label 记录的目录被删除时容器无法启动，统一评估判为阻断，managed 调用前报错。换容器的遮蔽检查不把替换已有 Toolkit 挂载视为遮蔽（commit 不含挂载内容）。
* 上述 profile.d 与 `ld.so.conf.d` 文件只存在于新镜像创建的容器中；`grant apply` 保存的是旧可写层，不带来它们。doctor 对运行中的容器检查，缺失时警告并提示 `agentbox upgrade` 从当前镜像补入。

## 6. 诊断

`status --details` 与 `doctor` 只读：

* 期望 GPU（全部/CDI/关闭）与实际请求（全部/CDI/关闭/不匹配/未知），驱动记录（一致/需重启/未知）；
* 宿主侧：toolkit 时 Toolkit hook 是否可见，cdi 时 CDI 是否启用、spec 是否存在且匹配当前驱动（第 1 节）；
* 实际共享内存容量、IPC 模式与生效容量，`/dev/shm` 挂载警告；
* 挂载的 Toolkit 路径与 `nvcc --version`（宿主执行）、宿主当前默认及两者是否一致；GPU workspace 无宿主 Toolkit 时以 info 说明原因；
* daemon `DefaultRuntime` 为 nvidia 或容器镜像 `Config.Env` 含 `NVIDIA_VISIBLE_DEVICES` 时，doctor 警告 `gpu = false` 仍可能经 NVIDIA runtime 暴露 GPU；Agentbox 不覆盖该变量。

不执行容器内 `nvidia-smi`、不创建探测容器、不做 CUDA 计算，不声称驱动或计算健康。
