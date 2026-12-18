# Python 镜像源与 conda

## uv / pip 镜像源

Linux managed 调用会刷新宿主 uv/pip 的镜像源配置，生成的文件经 `/etc/uv/uv.toml` 和 `/etc/pip.conf` 读取；宿主配置改变后下一次调用生效。

* 含凭据的 uv/pip URL 会被省略，由 doctor 报告。
* 宿主目录类设置（uv `cache-dir`、`python-install-dir`、`tool-dir`、`tool-bin-dir`）与本地路径 `find-links` 不写入，doctor 只列键名。
* 宿主配置文件无法解析时保留上一次生成的文件并警告，doctor 报警告。
* 不转发宿主代理设置。
* macOS 不注入这些宿主配置。

未启用缓存复用时，容器内 uv 使用 workspace HOME 中的私有缓存。

## 复用宿主 uv 缓存（`uv = true`）

在 workspace grant 的所有 TOML 表之前添加 `uv = true`，再运行 `agentbox grant apply .`。

**要求**：Linux rootless Docker（rootful Docker 拒绝 `uv = true`，macOS 不支持）；宿主已安装 uv；宿主已有 `/dev/fuse`、`fuse-overlayfs`、`fusermount3`；Docker ≥ 25；缓存所在父挂载支持向 rootless daemon 传播子挂载。宿主没有 uv 时 grant 校验、创建与 grant apply 报错；已有容器的宿主随后移除 uv 时 doctor 报错。

**行为**：

* 宿主缓存只读复用，新内容写入同一用户跨 workspace 共享的私有层；容器缓存路径固定为 `/opt/agentbox/cache/uv/merged`。
* 宿主缓存更新可直接可见，失效挂载在下一次 managed 调用恢复。
* 不可用时会话记录 `uv-cache-unavailable`，uv 访问缓存失败；doctor 在依赖或宿主缓存不可用时报错，只是视图未挂载或已过期时，容器运行中报警告（新会话或 `agentbox exec` 重新挂载），容器已停止只作提示。

宿主缓存应位于 workspace 之外，也不要通过其他 grant 将原目录暴露为可写。uv 的部分缓存元数据含绝对 archive 路径；若原目录另有可写入口，uv 可能沿该路径操作，联合视图的只读层无法保护这个额外入口。

### 真实硬链接

`uv = true` 同时启用真实硬链接（已在 uv 0.9.7 上验证）：镜像内启动器拦截链接请求，由宿主用户代办在真实文件系统上建立链接。

* 可链接目标为 workspace、grant 中同路径的 rw 挂载及该容器 HOME volume；目标与缓存须位于同一文件系统/dataset，且宿主用户与容器均有相应权限。
* 范围外（如 `/tmp`）、跨文件系统、archive 不一致或权限不足时，uv 退回复制并提示；绕过启动器直接运行映射的 uv 也会复制。
* `uvx`、`uv run --with` 在缓存中的临时环境会完整复制到私有层。
* 代办、socket 或 seccomp listener 不可用时 uv 报错；managed 调用记录 `uv-link-unavailable`，不使用 uv 的会话可继续，doctor 给出原因与恢复步骤。下一次 managed 调用尝试恢复代办。
* 启动器设置 `no_new_privs`，因此 `uv run sudo …` 无法提权；uv 退出后脱离其进程树继续运行的进程，其 `link`/`linkat` 返回 `ENOSYS`。

容器 helper 版本落后时 managed 调用会被阻断，先运行 `agentbox upgrade` 更新 helper（未启用 `uv = true` 的容器同样适用）。

doctor 的私有层占用按块统计，包含与 venv 硬链接共享的块，不能与 venv 占用简单相加。

### 清理私有层

私有写入层没有容量上限，可在容器内运行 `uv cache prune` 或 `uv cache clean 包名`；清理只影响该用户的联合视图，重挂时恢复被遮蔽的宿主条目。uv 0.9.7 不带包名的全量 `uv cache clean` 最后会尝试删除缓存根目录，因父目录只读报 EROFS，请按包清理。

若宿主清理 archive 后安装报缓存目录不存在，清掉对应包的失效引用，再重试原安装或同步命令。例如在 workspace 中运行：

```sh
agentbox exec . -- uv cache clean requests
# 随后重试原来的安装或同步命令
```

需要可用的包源或本地 wheel；离线且原包已不存在时无法恢复。此操作不修改宿主共享缓存，但影响该用户所有已授权 workspace 的联合视图，应等待其他 uv 任务结束再执行。宿主缓存中的失效引用仍在；再次清理私有层并重挂后若重现，可重复上述步骤，或在宿主修复缓存。

### 变更与撤销

* 宿主缓存位置改变后会重挂并删除旧写入层。
* 撤销 `uv = true` 后运行 `agentbox grant apply .`。
* 不可用时会卸载旧视图；若旧挂载无法卸载，则拒绝本次 managed 调用，恢复依赖或卸载权限后重试。
* `agentbox uninstall` 会卸载联合视图；手动卸载运行 `fusermount3 -u "${XDG_CACHE_HOME:-$HOME/.cache}/agentbox/uv/mnt/merged"`。

## 宿主托管 Python

`uv = true` 还会把宿主 uv 托管 Python 目录（宿主 `uv python dir` 的结果，受宿主 `UV_PYTHON_INSTALL_DIR`、`XDG_DATA_HOME` 影响，默认 `~/.local/share/uv/python`）以同路径**只读**挂载进容器，位于 HOME 下时嵌套在 HOME volume 中。因此以宿主托管 Python 创建的 venv 在宿主与容器中都能直接运行，反之亦然。

* 该目录在每次创建容器（首次创建、grant apply 换容器、reset）时解析，不存在时以宿主用户创建，记录在容器 label `agentbox.uv-python` 中。
* 之后宿主目录改变时，`agentbox status` 与 doctor 提示运行 `agentbox grant apply`；记录的目录被删除时 managed 调用报错，doctor 报 error。
* 较早创建的 `uv = true` 容器需要 `agentbox grant apply` 才获得该挂载；若容器 HOME 中同一路径已有容器自己安装的解释器，grant apply 会列出被遮蔽的路径并询问 `Continue? [y/N]`（非交互时需 `--yes`）。
* 宿主目录不是容器 uv 的默认目录时，创建容器时设置 `UV_PYTHON_INSTALL_DIR` 为该目录，容器 uv 因此能发现其中的解释器；默认目录时不设置，换容器时也会清除旧值。该变量与记录不符的旧容器不会自动迁移，status 与 doctor 提示 `agentbox grant apply`。
* 目录与 workspace、grant 或 Agentbox 自身挂载重叠时拒绝创建容器，不要把 `UV_PYTHON_INSTALL_DIR` 长期指向 workspace 内。

### 在容器内安装解释器

容器内显式运行的 `uv python install <版本>…` 与 `uv python upgrade <版本>…` 转交宿主：由宿主链接代办以宿主 uv、宿主镜像源与代理（取自最近一次 managed 调用时宿主环境中的 `HTTP(S)_PROXY`、`ALL_PROXY`、`NO_PROXY`、`SSL_CERT_FILE`、`UV_PYTHON_INSTALL_MIRROR` 等白名单变量，以及宿主 uv 配置）安装到上述宿主目录，挂载内立即可见，输出与退出码转发回容器。

* 每次 1–4 个版本，形如 `3.12`、`3.12.13`、`cpython-3.12.13` 或 `cpython-3.12.13-linux-x86_64-gnu`，不接受路径或 URL。
* `-q`、`-v`、`--no-progress`、`--color` 接受但不影响宿主输出，`--directory`、`--project` 只用于查找版本文件；改变写入位置、覆盖行为、下载来源或宿主 uv 配置的选项（如 `--force`、`--default`、`--reinstall`、`--install-dir`、`--mirror`、`--cache-dir`、`--config-file`、`--offline`）以及不认识的选项在容器内拒绝，需要时请在宿主执行。
* 不带版本的 `uv python install` 在容器内按 uv 的规则读取 `UV_PYTHON` 或最近的 `.python-versions`/`.python-version`（从当前目录或 `--directory`/`--project` 向上查找，最后是 `~/.config/uv` 中的同名文件），再把其中的版本转交；找不到时拒绝并提示指定版本。不带版本的 `uv python upgrade`（升级全部）拒绝，请列出版本。
* 宿主 uv 按其默认在宿主 Python 可执行入口目录（通常 `~/.local/bin`）写入 `python3.x` 等入口，与在宿主直接执行该命令相同。
* 同一用户同时只执行一个安装，其余排队；中断容器内命令（Ctrl-C）会结束宿主上的安装进程。转发给容器的输出最多 1 MiB，每次请求记录在代办日志中，doctor 汇总最近的失败。
* `uv python uninstall` 一律在容器内拒绝，请在宿主执行，以免删除宿主 venv 正在使用的解释器。
* `uv venv`、`uv sync`、`uv run` 需要宿主没有的版本而隐式下载时，会因目录只读失败（报错中没有额外提示），先运行 `uv python install <版本>`。

宿主与容器的系统 Python 不同；如希望两端总选中同一托管解释器，可在宿主 uv 配置中设置 `python-preference = "only-managed"`（Agentbox 不默认设置）。

### 检查与修复 venv

doctor 检查 workspace 根目录下每个 `.venv*` 的 `pyvenv.cfg` 与 `bin/python`，报告解释器在宿主和容器中能否启动（容器停止时只能判断位于宿主托管目录或 workspace 内的解释器）；doctor 不修改 venv。两端不能通用时可：

* 以托管 Python 重建：`uv python install 3.12`，`uv venv --python 3.12 .venv`，再 `uv sync`；有共享缓存硬链接时不重新下载。没有锁文件时先 `uv pip freeze > requirements.txt`，重建后 `uv pip install -r requirements.txt`。
* 同一 minor 版本改写解释器指向（保留已安装的包），在宿主执行：

  ```sh
  uv python install 3.12
  new=$(uv python find --managed-python 3.12)
  ln -sfn "$new" .venv/bin/python
  sed -i "s|^home = .*|home = $(dirname "$new")|" .venv/pyvenv.cfg
  ```

  补丁版本可能随之改变（例如 3.12.9 变为 3.12.13），`pyvenv.cfg` 中的 `version_info` 不会自动更新，结果不保证与原环境逐位一致；改写后用 `uv pip check` 检查。

容器内从源码编译的扩展（镜像 gcc 14 需要 `GLIBCXX_3.4.33`，glibc 2.41 高于 Ubuntu 24.04 宿主的 2.39）可能无法在宿主导入，集中于 flash-attn、apex 等 GPU 扩展；需在宿主重建该环境或重装该包。运行时 JIT 产物位于各自 HOME 的缓存中，不受影响。

也可手动把 Python 装在 workspace 内（不默认使用）：在宿主执行 `UV_PYTHON_INSTALL_DIR="$PWD/.venv-python" uv python install 3.12`，再以其中的解释器创建 venv，并把 `.venv-python` 加入 `.gitignore`。这样每个 workspace、每个版本各占一份完整解释器，也不能与缓存硬链接共享。

## 复用宿主 conda（`conda = true`）

在 workspace grant 的所有 TOML 表之前添加 `conda = true`，再运行 `agentbox grant apply .`。macOS 拒绝 conda grant。

* prefix 和现存包缓存以同路径只读挂载，conda 与宿主版本一致；新环境位于容器 HOME 的 `~/.conda/envs`，新包位于 `~/.cache/agentbox/conda-pkgs`。
* 支持 `conda create --offline` 复用已有包；跨挂载点会复制文件，环境本身仍占空间。建议环境内使用 `uv pip`。
* conda grant 会暴露只读 base 和 prefix 内的环境；conda 会合并多个配置源的 `envs_dirs`，prefix 下的宿主环境可能可以按名字激活（只读）。宿主用户目录 `~/.conda/envs` 中的环境不共享。
* 宿主 `.condarc` 中的 `proxy_servers`、本地路径的 `ssl_verify` 与 channel、携带凭据的 channel 与 `channel_alias` 不写入，doctor 以 omitted 列出。
* `conda init` 会改写容器 HOME 的 shell rc，按需启用。
* prefix 和缓存挂载路径不能是 `/`、`/usr`、`/usr/local`、`/opt`、`/home`、HOME 本身，也不能与其他 Agentbox 挂载重叠。
* prefix 在创建容器时固定，丢失时 managed 调用报错并给出恢复步骤，不会改用其他 conda；原地重装 prefix 后需按 doctor 提示运行 `agentbox grant apply`，新增的缓存目录不会自动挂载。
* 关闭 grant 后也需要运行 `agentbox grant apply`。
