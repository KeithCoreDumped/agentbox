# Host 侧状态与日志

## 1. 目录布局

遵循 XDG 风格,macOS 也使用同样路径。

```text
~/.config/agentbox/
    config.toml                 镜像 tag/digest、白名单、日志开关
    workspaces/<project>-<short-hash>.toml   workspace grant(02 §15),用户手写,可选
    profiles/                   预留

~/.local/state/agentbox/
    workspaces.json             managed workspace 列表
    locks/<workspace-id>.lock   provisioning 锁
    run/<container>/            bind mount 到容器 /run/agentbox
        container.json
        grants.json                           create 时的 grant 与挂载源 (dev, inode),供 doctor 比对(02 §15.4)
        reaper.lock
        exec/<exec-id>.lock
        exec/<exec-id>.pid
        exec/<exec-id>.claude-settings.json   Claude settings 投影(02 §8.3),会话结束删除
        exec/<exec-id>.files.json             附属配置文件清单(02 §8.4)
        files/                                附属配置文件快照
        aux-protocol                          容器内 agentbox-exec 协议缓存,create/start 时丢弃
    logs/
        agentbox.jsonl

~/.local/lib/agentbox/bin/      私有 shim 目录
~/.local/bin/agentbox           主 executable
```

不把状态散落到 workspace。reaper 以 `<exec-id>.lock` 为入口,并删除同 id 的 `<exec-id>.*`(含 settings 投影与清单)。这两类文件写在 lock 创建之前,若 shim 在此窗口被 SIGKILL 会残留;内容不是凭据,窗口很小。

## 2. Managed workspace 状态

`workspaces.json` 单文件,key 为 canonical path:

```json
{
  "schemaVersion": 1,
  "workspaces": {
    "/Users/alice/src/demo-app": { "profile": "default", "managedAt": "2026-09-21T16:00:00+08:00" }
  }
}
```

* 写入时用临时文件加 rename 保证原子;
* 读取不需要锁;写入用 `locks/workspaces.lock`;
* `agentbox unmanage PATH` 只删除条目,不 stop/rm 容器;容器在 `agentbox list` 中显示为 `unmanaged`,由用户决定是否删除。

## 3. 管理 CLI

至少预留:

```bash
agentbox manage [PATH]
agentbox unmanage [PATH]
agentbox list
agentbox inspect [PATH]
agentbox start [PATH]
agentbox stop [PATH]
agentbox rm [PATH]
agentbox recreate [PATH]
agentbox exec [PATH] -- <command>
agentbox image pull | update
agentbox logs [...]
agentbox doctor
```

`doctor` 至少检查:docker 可用、镜像存在、镜像 CLI 版本不比宿主新、shim 目录在 PATH 中且靠前、宿主 CLI 可解析且不是自身、Claude 所需 API key 环境变量是否存在、当前环境下的 Codex 凭据来源(`02` 第 8.1 节:报告 `env` 或 `host`;只设置 `AGENTBOX_CODEX_BASE_URL` / `AGENTBOX_CODEX_API_KEY` 其中之一时 fail 并指出缺失的变量名;`host` 来源下检查所选 provider 可解析出合法 endpoint、`auth.json` 为可安全读取且受支持的 API-key schema;`env` 来源下不因 `auth.json` 缺失或不受支持而 fail)、是否存在因指向 loopback 而不会转发的代理变量(`03` 第 2.2 节,warning,只列变量名)、宿主 Claude settings 可解析且列出被拒绝或丢弃的键(只列键名)、镜像内可解析 `statusLine` 命令、`[[session.files]]` 的宿主文件可读、镜像内 `agentbox-exec --aux-protocol` 与宿主清单协议一致、workspace grant 各项(`02` 第 15.6 节)。检查不得输出 key、`auth.json` 原文或任何环境变量值。

第一阶段只实现实际需要的子集。未来可增加 `profile`、`prune`。grant 以手写文件维护(`02` 第 15 节),不提供编辑子命令;`inspect` 显示 grant 文件路径与生效摘要,`list` 的 stale 原因包含 image、profile 与 grant(grant 显示为 `stale-grant` / `grant-error`,见 `02` 第 15.4 节)。

## 4. 执行日志

日志是正式功能。每次 invocation 追加一行 JSON 到 `logs/agentbox.jsonl`,单行小于 4 KB 以保证多进程并发 append 的原子性;按大小轮转,保留有限份数。

字段:

```json
{
  "time": "2026-09-21T16:00:00+08:00",
  "event": "session",
  "cli": "claude",
  "mode": "managed",
  "reason": "workspace-match",
  "cwd": "/Users/alice/src/demo-app/packages/web",
  "workspace": "/Users/alice/src/demo-app",
  "workspaceId": "a84d21c7...",
  "container": "demo-app-managed-a84d21c7e2f1",
  "profile": "default",
  "containerCreated": false,
  "execId": "...",
  "argShape": ["--print", "--input-format", "stream-json", "--output-format", "stream-json"],
  "argc": 9,
  "childPid": 12345,
  "durationMs": 184000,
  "exitCode": 0,
  "errorCategory": null
}
```

* host passthrough 因进程替换只写 `event: "passthrough"` 的 start 记录,无 duration/exitCode;
* `reason` 记录 routing 命中的规则(`managed-env-guard`、`mode-override`、`host-command`、`version-probe`、`workspace-match`、`no-match`);
* `errorCategory` 取 `agentbox` / `docker` / `provisioning` / `cli` 之一;
* `droppedEnv`(可选,managed session)列出因指向 loopback 而未转发的代理变量名(`03` 第 2.2 节),只记名字,不记值;为空时省略;
* `codexCredentialSource`(managed Codex session)记录本次生效的 Codex 凭据来源 `env` 或 `host`(`02` 第 8.1 节),只记来源名,不记 endpoint 或 key;凭据来源解析失败而拒绝的会话(`event: "reject"`)不写该字段;
* `configSkipped`(可选,managed Claude session)列出因调用者自带 `--settings` 而未应用的投影键名,不含值;为空时省略;
* `configWarnings`(可选,managed session)列出被拒绝、被丢弃或类型不受支持的配置键及原因,不含值;为空时省略。被拒绝/被丢弃的键不写 CLI stderr,由本字段与 `doctor` 承担;例外是宿主 settings 文件整体不可读或不可解析,此时投影整体失效,同时写 stderr 警告。

## 5. 隐私

默认绝不记录:prompt、模型输出、stdout、stderr、源码、API key、任意环境变量、完整 argv 值。

`claude -p "<prompt>"` 的 prompt 直接出现在 argv 中,因此 argv 记录采用 **白名单制**:只有白名单中 flag 的值被保留(如 `--output-format`、`--input-format`、`--model`),其他 flag 的值一律记为 `<redacted>`,位置参数记为 `<arg>`。可选记录 argv 的 sha256。

可提供显式 debug/sensitive logging mode,默认关闭。
