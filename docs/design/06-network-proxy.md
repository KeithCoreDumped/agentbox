# Network proxy 与 API 凭据网关

## 1. 启用与平台

默认网络已支持宿主 loopback 环境代理（`03` §2.2），不需要配置本章的强制代理。`network = "proxy"` 用于强制与隔离，行为不变。

代理按 workspace grant 启用。在 `agentbox manage` 生成的 grant 文件(`agentbox grant edit <workspace>`)中增加顶层 `network = "proxy"`,然后执行 `agentbox grant apply <workspace>`(edit 会询问是否立即应用)。省略或写 `"default"` 维持 Docker 默认网络,旧 grant digest 不变。网络选择进 grant digest;切换需要换容器(保留可写层),不能原地改已有容器。

当前支持 Linux Docker Engine,包括能从宿主进程访问 Windows loopback 代理的 WSL2 mirrored。Docker Desktop / OrbStack 的 relay 与网关拓扑尚未验证,本次明确拒绝代理启动。普通 workspace 继续支持原有平台。

宿主 `config.toml` 示例:

```toml
[proxy]
mode = "host"
subnet = "198.51.100.0/24"
egress_subnet = "203.0.113.0/24"
final = "proxy"                   # proxy | direct | reject
reject = ["full:blocked.example"]
direct = ["example.org", "192.168.50.0/24"]
proxy = ["keyword:api"]

[proxy.host]
upstream = "socks5://127.0.0.1:7890" # http 或 socks5,显式端口
relay_port = 17890

[proxy.gateway]
enable = true                    # 默认 false
port = 18080
```

`[proxy]` 可省略;只有启用了代理的 workspace 才要求它存在。镜像独立于 managed 镜像,由 `agentbox upgrade` 一并拉取,代理 workspace 启动时缺失也会自动拉取。镜像版本由 agentbox 内置(`proxy.DefaultImage`,当前 `docker.io/metacubex/mihomo:v1.19.32`):渲染配置、启动脚本与宿主 L2 helper 依赖该版本的入口、配置目录、`ip`/`iptables`/physdev 与内置 geodata,升级 agentbox 时随之更新并标记 `stale-proxy`。`image` 是高级选项,仅用于指向同一版本的镜像站或私有仓库副本;`digest` 可固定该副本。设置了不同于内置值的 `image` 时,`proxy status` 显示覆盖、doctor 给出警告。URL 用户名密码只保存在宿主的私有配置与快照中,`config show` 脱敏,配置错误不打印原文。`[proxy]` 的语义校验在代理 workspace 的入口、`config check`、`grant check`(仅 `network = "proxy"` 的 grant)与 doctor 中执行;配置有误只影响代理 workspace,普通 workspace 照常使用。

## 2. 拓扑与内核边界

```text
workspace(198.51.100.128/25,无 NET_ADMIN)
    默认路由、DNS -> sidecar 198.51.100.2
    internal bridge: agentbox-proxy / abx-proxy

sidecar: 官方 mihomo,NET_ADMIN,/dev/net/tun,system TUN
    第二网卡 203.0.113.2 -> agentbox-proxy-egress
    keeper 203.0.113.1:17890 -> 宿主 loopback upstream
    网关出站 mixed 203.0.113.2:7891
```

两个网络使用固定 gateway `.1`,sidecar 固定 `.2`,Docker 动态分配范围为各 subnet 上半段。internal bridge 使用 `inhibit_ipv4=true`,宿主不持有其 IPv4 地址。subnet 必须为 canonical IPv4、前缀不长于 /24,互不重叠,避开 10/8、loopback、fake-IP 与 multicast 范围。已部署网络不支持修改 subnet 或替换 network ID;已有容器的启动必须使用原拓扑。

Docker 的 bridge netfilter 会在流量进入 TUN 前拒绝 internal 网桥中的转发。临时 `--network host --cap-add NET_ADMIN` helper 幂等安装 `DOCKER-USER` 规则:仅接受 `-i abx-proxy -o abx-proxy -m physdev --physdev-is-bridged`,comment 为 `agentbox-proxy-l2-v1`。不改全局 sysctl,不放行跨网桥/宿主路由。缺少 `DOCKER-USER`、physdev 或兼容 iptables 后端时启动失败。keeper 自身不需要 root。

sidecar 启动脚本在打开监听器前按 IP 找出两张网卡,安装防护:

- INPUT 拒绝 workspace 网卡到 egress 地址的连接;FORWARD 拒绝 internal -> egress 绕过 TUN;
- OUTPUT 拒绝两个保护 subnet,只有固定 routing-mark、TCP、keeper 地址及指定端口的 relay/网关连接例外;
- 已建立连接可返回。DIRECT 域名解析到保护地址仍受内核拒绝,不能借 DNS 解析绕过规则。

ws 只连接 internal 网络,只读挂载本容器的 `/etc/resolv.conf`,nameserver 为 sidecar。启动后临时 managed 镜像 helper 以 NET_ADMIN 注入默认路由,ws 自身连 `sudo ip route` 也无权修改。路由标记保存 Docker `StartedAt`;外部 restart 后下一次会话重新注入。DNS UDP/TCP 53 均由 TUN 劫持,默认 fake-IP、system nameserver,同一 sidecar stop/start 保留 fake-IP 缓存。

## 3. 策略与 standalone

规则顺序是保护 subnet REJECT、reject、direct、proxy、standalone 原生 rules、最后 MATCH。裸域名是 DOMAIN-SUFFIX,`full:` 是 DOMAIN,`keyword:` 是 DOMAIN-KEYWORD,IPv4/CIDR 是带 `no-resolve` 的 IP-CIDR。规范化后重复项报错。

host 模式的 loopback upstream 经 keeper TCP relay;只接受 sidecar egress 地址,不承担通用转发。非 loopback upstream 由 sidecar 直接连接。loopback SOCKS5 relay 不提供 UDP。

standalone 使用宿主 YAML,例如:

```toml
[proxy]
mode = "standalone"
[proxy.standalone]
config = "~/.config/agentbox/mihomo.yaml"
target = "my-proxy-group"
```

`target` 必须是 YAML 中的节点或组名。节点、provider、组、DNS 上游和原生 rules 可复用;路由 mark 不允许用户指定。Agentbox 保留 mode、各代理/管理监听器、allow-lan、bind-address、控制器/UI/secret、tun、interface-name、routing-mark、ipv6、iptables、dns.enable/listen/ipv6、profile.store-fake-ip、hosts.gw.agentbox,以及 agentbox 专用节点/监听器名。`config check` 一次列出全部冲突键,退出 95。

原生 MATCH 与显式 `proxy.final` 冲突;没有 MATCH 时补 `MATCH,<final>`。`config check` 还运行官方镜像 `mihomo -t`,渲染/校验失败不破坏正在运行的版本。

## 4. 生命周期与锁

锁顺序为 workspace -> proxy。创建 ws 持 proxy 独占锁,确保网络、写 DNS 文件并执行 docker create。启动先确保组件就绪,随后持 proxy 共享锁确认 active/sidecar/keeper、启动 ws 并注入路由;换锁间隙被空闲 keeper 停掉时重新 ensure。已有组件就绪时使用共享锁快速路径。创建与停止后启动完整校验拓扑;运行中的 ws 只用部署拓扑和容器 inspect 元数据检查唯一网络附件、NetworkID 与拓扑 digest,不重读用户配置或再次 inspect 网络。路由处理前用最新容器元数据再次检查附件。

宿主 `proxy/` 保存 pending 与 active 的 digest 快照,包含配置、实际镜像 ID、平台、network ID、桥名和防护版本。`active.json` 状态为 applying/ready/failed。正在运行的版本始终使用 active 配置;修改文件只标 `stale-proxy`,不会混用新端口/开关/上游。显式 `config apply` 或组件停止后启动才应用变更。应用失败记录 failed 并停止组件,拒绝新会话;重试重新应用。sidecar 仍在运行且 active 为 applying 时,若 snapshot 可读、sidecar digest 与部署拓扑匹配,使用部署快照确认 L2、TUN/DNS 与 keeper 就绪后提交 ready,不重建 sidecar。active 缺失、损坏、版本/拓扑不匹配或为 failed 时要求显式 `config apply`。新版本就绪后删除 pending 与其他 active 快照。

keeper 用继承的 flock 保证单实例,Unix 控制 socket 0600。全部 TCP 监听完成后发布健康状态。每 5 秒清理失效凭据,检查 sidecar 与运行中的代理 ws。最后一个 ws 停止约 30 秒后,持独占锁重查再停止 sidecar并退出;外部 docker stop 同样覆盖。网络保留供后续容器复用。sidecar 停止时 ws 断网;keeper 失效时 relay/网关失败,DIRECT 仍可用。下一次会话恢复组件,没有直连降级。

## 5. 凭据网关

只在代理 workspace 的 active gateway 开启时替换凭据。Claude 的 ANTHROPIC_API_KEY/AUTH_TOKEN、Codex 配置桥的实际 key、Grok 的 XAI_API_KEY 在宿主解析,每次会话换成 `agentbox-` 加 32 位随机十六进制 token。容器仅获得 token 和 `http://gw.agentbox:8080`;Codex 投影 base_url 同样替换。普通 `agentbox exec` 也替换已知 Claude/Grok 环境凭据,两条路径共用同一替换逻辑。网关开启时,其他由内置规则允许、名字以 `_KEY`/`_TOKEN`/`_SECRET` 结尾而网关不替换的变量（如 `CLAUDE_CODE_OAUTH_TOKEN`）不转发,提示码 `gateway-withheld`,只记变量名。Bedrock/Vertex 保持原路径并提示 bypass,此时不扣留 Anthropic/Claude 变量;`ANTHROPIC_CUSTOM_HEADERS` 等自定义 headers 仍照常透传,可能含凭据。

用户列表拒绝的宿主变量在网关中视同未设置。拒绝网关接管所用的端点变量时，对应凭据被扣留。用户额外追加的变量按原值转发。

在 docker exec 前持 exec 锁与宿主专用 gw-index session 锁,先写撤销索引,再原子发布 `gw/<sha256(token)>.json`。目录 0700、文件 0600,登记含 container ID、exec ID、active digest,拒绝符号链接和不安全权限。宿主 gw-index 锁及索引不挂进容器。

网关每次验证登记、索引、会话锁,比对 keeper 固定的 active digest,并查询 Docker 容器状态,不缓存;状态未知也返回 401。版本变化前先停旧 keeper,请求路径不重读 active.json 或 snapshot。只接受 x-api-key 或 Bearer token,拒绝绝对 URI 与 CONNECT。清除常见认证头/ Cookie,按登记写真实认证,将 endpoint 前缀与请求路径拼接。HTTPS 由 keeper 校验证书,经 mixed CONNECT;HTTP 允许可信 sidecar 看见认证头。流式响应与 WebSocket upgrade 保持透传,不设整体请求超时。

正常退出先撤销再释放锁。SIGKILL 释放宿主 session 锁后 token 立即无效,reaper 清理对应 exec,不在退出时全局扫描;keeper 定时补清索引,覆盖启动中断与 reaper 提前退出。keeper 正常退出清空登记,崩溃后恢复先清旧登记。网关日志只含 exec ID 和状态码,不写 key、请求体、URL/查询串。运行中的 token 仍可用于合法 API 调用,网关不限制模型或额度。

代理 ws 不转发任何大小写的 `*_proxy`,包括 NO_PROXY,避免 TUN 与 CLI 代理叠加。执行日志 `gatewayEnv` 与 `droppedEnv` 只写变量名。

## 6. 命令与验证

| 命令 | 行为 |
|---|---|
| `agentbox proxy status` | 配置/active、平台、网络、sidecar、keeper/监听、登记数、ws 路由及 stale |
| `agentbox config check` | 有 `[proxy]` 时渲染、mihomo -t、宿主 loopback TCP 探测;不创建网络。平台不支持代理时跳过这些运行时检查并警告 |
| `agentbox config apply` | 应用新快照并重启组件;进行中的连接和 token 失效 |
| `agentbox proxy stop [--force]` | 停止组件;仍有代理 ws 时必须 --force |
| `agentbox logs --proxy [-f]` | sidecar 与 keeper 日志,follow 两者;keeper 按 4 MiB 轮转保留一份 |

list/status/doctor 显示 network: proxy、proxy-down、route-missing、stale-proxy。doctor 只读检查平台、配置、镜像、网络、host route、upstream 与组件状态,不会启动 helper 或容器。配置错误退出 95,代理准备失败退出 92。

实现背景与真实环境验证见 [计划](../plans/261009-network-proxy-sidecar.md)。
