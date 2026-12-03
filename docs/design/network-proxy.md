# Network proxy 与 API 凭据网关

## 1. 定位与平台

默认网络的 workspace 已能经 stdio 隧道使用调用方的宿主 loopback 代理([会话执行](session-execution.md#22-宿主-loopback-代理转发)第 2.2 节),但不读代理变量的程序仍会直连。`network = "proxy"` 用于强制与隔离:workspace 的全部流量经 mihomo sidecar 的 TUN,按规则走上游、直连或拒绝,代理链路不可用时失败而不退回直连(fail-closed);可选的凭据网关让真实 API key 不进入容器。启用方式、配置键、示例与命令见 [配置](../user/configuration.md#workspace-网络代理)。

* 按 workspace grant 启用,网络选择进 grant digest。`resolv.conf` 挂载与网络附件只能在创建时设置,切换需要换容器(保留可写层),不在线 `network connect`。
* 全局只有一个 sidecar、一份 `[proxy]` 配置,不按 workspace 绑定不同代理或规则;各代理 workspace 之间不做网络隔离。
* 只支持 rootful Linux Docker Engine,包括 WSL2 mirrored(宿主进程能访问 Windows loopback 代理)。平台按 `docker info` 的 OperatingSystem 判定:Docker Desktop / OrbStack 的 `--network host` 指向其虚拟机,宿主进程绑不到容器网络地址,relay 与网关拓扑不成立,代理启动被拒绝;rootless Docker 同样拒绝。WSL2 NAT 模式连不到 Windows loopback,不在支持范围内。普通 workspace 不受影响。
* 镜像固定为官方 mihomo(版本内置于 `proxy.DefaultImage`),渲染配置、启动脚本与宿主 L2 helper 依赖该版本的入口、配置目录、`ip`/`iptables`/physdev 与内置 geodata,随 agentbox 升级并标记 `stale-proxy`。Agentbox 不自建代理镜像;relay 与网关都在宿主 keeper 进程中实现。
* `[proxy]` 只对代理 workspace 是必需的;其语义校验在代理 workspace 的入口、`config check`、`grant check`(仅 `network = "proxy"`)与 doctor 中执行,并在维护操作写 journal 之前完成,配置有误只影响代理 workspace。URL 中的用户名密码只保存在宿主私有配置与快照中,所有输出脱敏。

## 2. 拓扑与内核边界

```text
workspace(198.51.100.128/25,无 NET_ADMIN)
    默认路由、DNS -> sidecar 198.51.100.2
    internal bridge: agentbox-proxy / abx-proxy

sidecar: 官方 mihomo,NET_ADMIN,/dev/net/tun,system TUN
    第二网卡 203.0.113.2 -> agentbox-proxy-egress
    keeper 203.0.113.1:<relay_port> -> 宿主 loopback upstream
    网关入口 tunnel 198.51.100.2:8080 -> keeper 网关
    网关出站 mixed 203.0.113.2:7891
```

sidecar 当网关、ws 接入 internal 网络,而不是 `--network container:<sidecar>`:后者与 `--hostname` 冲突,并让所有 ws 共享 localhost 与端口。

两个网络使用固定 gateway `.1`,sidecar 固定 `.2`,Docker 动态分配范围为上半段,sidecar 重建后 ws 路由仍然有效。默认网段取 RFC 5737 文档地址,避开 10/8、私有网段、Tailscale CGNAT、Docker 默认地址池与 fake-IP 常用的 198.18/15。出口网络须显式 `--gateway`,只给 `--ip-range` 时 Docker 会选 `.128` 为网关。internal bridge 使用 `inhibit_ipv4=true`,宿主不持有其 IPv4 地址,ws 访问不到宿主上监听 0.0.0.0 的服务。

subnet 必须为 canonical IPv4、前缀不长于 /24、互不重叠,避开 10/8、loopback、fake-IP 与 multicast。已部署网络不支持修改 subnet:停止的容器记录原 NetworkID,删除网络后即使同名重建 ID 也不同,容器再启动会报 network not found;已有容器的启动必须使用原拓扑。

Docker 的 bridge netfilter(`bridge-nf-call-iptables=1` 时网桥内二层转发也经过 iptables)会在流量进入 TUN 前 DROP internal 网桥中目的地址不在网桥网段的报文,sidecar 内的策略路由绕不过。临时 `--network host --cap-add NET_ADMIN` helper 因此幂等安装 `DOCKER-USER` 规则:仅接受 `-i abx-proxy -o abx-proxy -m physdev --physdev-is-bridged`,comment 为 `agentbox-proxy-l2-v1`。不改全局 sysctl,不放行跨网桥或宿主路由。会话前确认规则存在,Docker 重启后恢复;缺少 `DOCKER-USER`、physdev 或兼容 iptables 后端时启动失败。网络 ID、网桥名与规则版本计入拓扑 digest。keeper 自身不需要 root。

sidecar 启动脚本在 exec mihomo 前按已配置的 `.2` 地址找出两张网卡(重启后 eth0/eth1 可能互换),安装防护:

- INPUT 拒绝 workspace 网卡到 egress 地址的连接;FORWARD 拒绝 internal -> egress 绕过 TUN;
- OUTPUT 拒绝两个保护 subnet,只有固定 routing-mark、TCP、keeper 地址及指定端口的 relay/网关连接例外;
- 已建立连接可返回。允许 DIRECT 的域名先得 fake IP、选路后解析到保护地址时,仍被内核拒绝,不能借 DNS 绕过规则。规则中的保护网段 REJECT 不能单独作为边界:fake-IP 连接匹配规则时目标 IP 可能尚未解析。

ws 只连接 internal 网络,只读挂载 run 目录中生成的 `/etc/resolv.conf`(nameserver 为 sidecar);较新的 Docker 在 internal 网络中不转发外部 DNS,不能用内置 127.0.0.11。启动后由临时 managed 镜像 helper 以 `--network container:<ws> --cap-add NET_ADMIN` 注入默认路由;ws 无 NET_ADMIN,`sudo ip route` 也无权修改。路由随网络命名空间消失,标记文件保存注入时容器的 `StartedAt`,外部 restart 后下一次会话重新注入;注入失败时停止 ws 并以 92 失败。DNS UDP/TCP 53 均由 TUN 劫持,默认 fake-IP、system nameserver;开启 `store-fake-ip`,同一 sidecar stop/start 保留映射,重建则不继承。不开启 external-controller:ws 有 sudo,controller 可达即可改规则。

## 3. 策略渲染

规则顺序是保护 subnet REJECT、reject、direct、proxy、standalone 原生 rules、最后 MATCH;用 `reject`/`direct`/`proxy` 三个列表加 `final` 表达,而不是"黑名单/白名单"模式,因为两者在不同语境下含义相反。列表写法到 mihomo 规则的映射见 `internal/proxy`;IPv4/CIDR 一律 `no-resolve`,不主动触发 DNS。默认三个列表为空、`final = "proxy"`,不隐含任何宿主或局域网访问。

* host 模式:配置完全由 Agentbox 生成。loopback upstream 经 keeper 的纯 TCP relay,协议类型与认证照抄 upstream,由宿主代理自己校验;relay 只接受 sidecar egress 地址,不承担通用转发,不转发 UDP(端口转发后的 SOCKS5 UDP 无法工作)。非 loopback upstream 由 sidecar 直接连接。
* standalone 模式:复用用户的完整 mihomo YAML(节点、provider、组、DNS 上游、原生 rules)。出现 Agentbox 管理的键(模式、各监听器、allow-lan、控制器、tun、routing-mark、dns 监听等,清单见 `internal/proxy`)时报配置错误并一次列出全部冲突,不做覆盖;路由 mark 不允许用户指定,避免覆盖内核防护例外。原生 MATCH 与显式 `final` 冲突;没有 MATCH 时补 `MATCH,<final>`。
* 渲染结果经官方镜像 `mihomo -t` 校验;渲染或校验失败不影响正在运行的版本。

## 4. 生命周期与锁

锁顺序为 workspace -> proxy,反向不允许。创建代理 ws 时持 proxy 独占锁确保网络、写 resolv.conf 并执行 docker create,不等到 start 才建网络。启动先确保组件就绪(网络、L2 规则、active 配置、sidecar、keeper),随后改持 proxy 共享锁确认 active/sidecar/keeper,启动 ws 并注入路由;换锁间隙被空闲 keeper 停掉时重新 ensure。已有组件就绪时走共享锁快速路径。创建与停止后启动做完整拓扑校验;运行中的 ws 只用部署拓扑与容器 inspect 元数据检查唯一网络附件、NetworkID 与拓扑 digest,不重读用户配置。sidecar 镜像缺失时自动拉取。

宿主 `proxy/` 保存 pending 与 active 的 digest 快照(配置、实际镜像 ID、平台、network ID、桥名、防护版本),`active.json` 状态为 applying/ready/failed。正在运行的组件始终使用 active 快照:修改配置只标 `stale-proxy`,不会混用新端口、开关或上游,以免打断其他 workspace 的会话。显式 `config apply` 或组件停止后再启动时才应用变更:先停旧 keeper/sidecar 并撤销旧 token,再启动并验证新版本,就绪后发布 active。应用失败记录 failed 并停止组件,拒绝新会话。sidecar 仍在运行且 active 为 applying 时,若快照可读且 digest、拓扑匹配,确认 L2、TUN/DNS 与 keeper 就绪后提交 ready,不重建 sidecar;active 缺失、损坏、不匹配或为 failed 时要求显式 `config apply`。

keeper 是宿主侧分离进程,沿用 reaper 的拉起方式,以继承的 flock 保证单实例,Unix 控制 socket 0600,全部 TCP 监听完成后才发布健康状态,逐连接 recover。它每 5 秒清理失效凭据并检查 sidecar 与运行中的代理 ws;最后一个 ws 停止约 30 秒后(覆盖维护时的停旧启新),持独占锁重查后停止 sidecar 并退出,外部 `docker stop` 同样覆盖。网络保留供后续容器复用。sidecar 停止时 ws 断网;keeper 失效时 relay 与网关失败,显式 DIRECT、standalone 节点与非 loopback 上游不受影响。下一次会话恢复组件,没有直连降级。sidecar、keeper 与宿主代理都是单点,由 `proxy status` 与 doctor 报告。

## 5. 凭据网关

只在 active 快照开启网关时、对代理 workspace 生效。Claude 的 `ANTHROPIC_API_KEY` / `ANTHROPIC_AUTH_TOKEN`、Codex 配置桥的实际 key、Grok 的 `XAI_API_KEY` 在宿主解析,每次会话换成 `agentbox-` 加 32 位随机十六进制 token;容器只获得 token 与 `http://gw.agentbox:8080`(Codex 投影的 base_url 同样替换)。shim 会话与 `agentbox exec` 共用同一替换逻辑。

* 只有内置规则转发的变量参与网关;用户追加的变量按原值转发。用户拒绝的端点变量使对应凭据被扣留。
* 网关开启时,内置规则允许、名字以 `_KEY`/`_TOKEN`/`_SECRET` 结尾而网关不替换的变量不转发,提示 `gateway-withheld`;`agy` 不接入网关,其 `GEMINI_API_KEY` 因此被扣留([agent 配置](agent-config.md#91-认证模式)第 9.1 节)。
* Bedrock/Vertex 保持原路径,提示 `gateway-bypassed`,不扣留 Anthropic/Claude 变量。`ANTHROPIC_CUSTOM_HEADERS` 等自定义 headers 照常透传,可能含凭据。

登记:docker exec 前持 exec 锁与宿主专用的 gw-index 会话锁,先写撤销索引,再原子发布 `gw/<sha256(token)>.json`(含 container ID、exec ID、active digest)。目录 0700、文件 0600,拒绝符号链接和不安全权限;gw-index 锁与索引不挂进容器,不以容器可写文件作为鉴权或撤销依据。

网关在 keeper 内实现:sidecar 的 tunnel 监听器把 `gw.agentbox:8080` 转到 keeper,不经规则。每个请求验证登记、索引与会话锁,比对 keeper 固定的 active digest,并查询 Docker 容器状态,不缓存,状态未知也返回 401;请求路径不重读 active.json。只接受 x-api-key 或 Bearer token,拒绝绝对 URI 与 CONNECT,不是开放代理。清除认证头与 Cookie 后按登记写入真实认证,把请求路径拼接在登记的 endpoint 前缀之后。出站经 sidecar 的 mixed 监听器,API 流量与 ws 的其他流量走同一套规则与上游;HTTPS 由 keeper 校验证书并经 CONNECT 隧道,HTTP 出站时可信的 sidecar 能看见认证头。流式响应与 WebSocket upgrade 透传,不设整体超时。ws 到网关是 internal 网络上的明文 HTTP,只承载 token。

撤销:正常退出先撤销再释放锁。shim 被 SIGKILL 后宿主会话锁释放,token 立即失效,reaper 清理对应 exec;keeper 定时按索引补清,覆盖启动中断与 reaper 提前退出;keeper 正常退出清空登记,崩溃后恢复先清旧登记。网关日志只含 exec ID 和状态码。token 在会话期间可用于合法 API 调用,网关保证 key 不进容器,不限制模型或额度。

代理 ws 不转发任何大小写的 `*_proxy`(包括 `NO_PROXY`),避免 TUN 与 CLI 代理叠加。执行日志 `gatewayEnv` 与 `droppedEnv` 只写变量名。

## 6. 诊断

`list`、`status`、`doctor` 显示 `network: proxy`、`proxy-down`、`route-missing`、`stale-proxy`;会话以同名 code 提示。doctor 只读检查平台、配置、镜像、网络、宿主路由重叠、upstream 可达性与组件状态,不启动 helper 或容器。keeper 日志按 4 MiB 轮转保留一份,与 sidecar 日志一起由 `agentbox logs --proxy` 显示。配置错误退出 95,代理准备失败退出 92。
