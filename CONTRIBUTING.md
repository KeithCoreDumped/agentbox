# 贡献指南

## 从源码构建

```bash
make install
```

构建 CLI，安装到 `~/.local/bin`（`BIN_DIR` 可改）并运行 `agentbox setup`。源码构建默认使用 `agentbox-base:dev` 镜像；发布版 CLI 默认使用与版本对应的 `agentbox-base:eE-rR`。`make dist VERSION=vX.Y.Z DEFAULT_IMAGE=...` 生成 `scripts/install.sh` 使用的发布压缩包与 `SHA256SUMS`。

验收需要保留现有 CLI 版本时，`image/build-validation.sh BASE_IMAGE NEW_VALIDATION_TAG [unversioned|REVISION]` 在本地已有的 base 镜像上叠加由当前 checkout 编译的 helper，不下载 CLI 更新；结果带 validation-only label，默认清除 revision label 成为 unversioned 镜像，不是发布环境。tag 须为新 tag，请用全新的测试 workspace。详见脚本头注释。

## Docker E2E

选择与 `environment/epoch` 对应的已发布 revision。以下以 e2-r9 为例，旧 CLI 用于迁移用例。

```bash
(
  set -eu
  tag=e2-r9
  work=$(mktemp -d)
  trap 'rm -f "$work/agentbox-old"; rmdir "$work"' EXIT
  docker pull "ghcr.io/keithcoredumped/agentbox-base:$tag"
  docker pull "ghcr.io/keithcoredumped/agentbox-env:$tag"
  docker pull ghcr.io/keithcoredumped/agentbox-base:e2-r5
  docker pull ghcr.io/keithcoredumped/agentbox-env:e2-r5
  scripts/build-e2e-old-cli.sh "$work/agentbox-old"
  ABX_E2E=1 ABX_E2E_IMAGE="ghcr.io/keithcoredumped/agentbox-base:$tag" \
    ABX_E2E_OLD_CLI="$work/agentbox-old" \
    ABX_E2E_OLD_IMAGE=ghcr.io/keithcoredumped/agentbox-base:e2-r5 \
    go test -count=1 -timeout 30m -tags agentbox_e2e_volume -run '^TestE2E' -v ./internal/container/
)
```

同一个 Docker daemon 上串行运行，测试共用隔离的 `agentbox-e2e-homes-v1` 卷。GitHub Actions 的 `ci` 可手动运行，输入同一个 `image_tag`，覆盖 amd64、arm64 上的 rootful containerd image store 和 rootless Docker。

用 `go test -c` 生成测试二进制时，保留默认的 `container.test` 文件名或 `.test` 后缀。测试进程用此后缀跳过后台 reaper。

## 设计文档

按组件组织设计文档，从 [设计概览](docs/design/overview.md) 进入。

- 文档描述当前实现。改动时就地更新，去掉日期、演变过程和验收经过。
- 设计文档记录机制、不变量和不显然的约束。字段清单、报错文案和参数表等细节放在代码注释或测试中。
- [用户文档](README.md#文档)维护命令、配置键、可观察行为和示例。设计文档涉及这些约定时链接相应的用户文档。

## 发布流程（维护者）

版本号 `vE.R.P` 绑定已发布的环境 `eE-rR`：主版本是 compat epoch，次版本是环境 revision，修订号只更新 CLI。tag 不构建镜像，`vE.R.0` 须在 main 上对应环境镜像发布完成后再打。`vE.R.P-alpha.N`、`-beta.N`、`-rc.N` 发布为预发布版本，默认安装不会取到，用 `install.sh --version` 指定后测试，通过后在同一提交打正式 tag。


1. 将用户可见的变化写入相关文档，为准备发布的版本在 [CHANGELOG.md](CHANGELOG.md) 写好 `## <tag>` 一节。正式版发布时，确保设计文档反映该版本现状。
2. 本地运行 `scripts/check-user-docs.sh`，检查文档链接、设计文档的日期规则和 CHANGELOG 标题，然后合入 main。
3. 打 tag 并推送。

   ```bash
   git tag vX.Y.Z && git push origin vX.Y.Z
   ```

[发布工作流](.github/workflows/release.yml)校验 epoch、镜像与 helper 协议，构建 `dist/`，在本仓库创建 release 并上传构建产物。Release notes 取自根目录 CHANGELOG 中对应的版本。预发布 tag 会生成 prerelease，已存在的 release 保留原样。
