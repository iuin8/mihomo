# 规格：EasyTier 出站 TUN 模式（fork-only）

> **现状（2026-10-03）**：本文的选项契约与验收标准仍然有效 ✓。此后新增/变化的部分：
> ① 家侧配置需要 `prewarm: true` ✓（服务端预启动实例，见 `examples/home/gateway.example.yaml` 的 `prewarm: true`）；
> ② 家侧镜像已发布为 `ghcr.io/iuin8/mihomo`（纯 mihomo，无入口脚本 ✓）；
> ③ NAT 由 EasyTier 自身完成，**不再需要 iptables** ✓（实测：家侧 TUN 模式下 guest 自身 SNAT）；
> ④ **2026-12-04：`tun: true` 不再要求静态 `ipv4`** —— 省略时 guest 用 DHCP 自动分配，
>    host TUN 跟随 guest 实际地址并随迁移热替换（见 §3.1/§3.4；设计：
>    `net-connect/research/easytier-tun-auto-address-design.md`）。

> 状态：草案 → 实现中。本文是 SDD 产物：先定契约与验收标准，再写测试，最后写实现。
> 分支：`fa/easytier-tun`。上游共享文件的改动必须小块 + `// FORK:` 标注。

## 1. 问题与目标

mihomo 内嵌的 EasyTier 核（WASI）**永远强制 `no_tun = true`**（`component/easytier/toml.go` 的
`ApplyRequiredFlags`），于是它没有 L3 接口，只能把每条流交给宿主逐协议转发。实测后果：

- 作为**客户端**（主动拨号）可用：与 native 家侧配对时 20MB @ 8.4 MB/s；
- 作为**被访问端**不可用：WASI↔WASI 的 TCP 通路建立不起来（家侧宿主零中继调用）。

目标：给 `easytier` 出站一个可选的 **TUN 模式**——宿主（mihomo）用 `sing-tun` 建一块 TUN 设备，
用 `SendPacket`/`ReceivePacket` 把裸 IP 包在设备与 EasyTier 实例之间搬运。这样节点成为真正的 L3
接口，**TCP/UDP/ICMP 一视同仁**，家侧 mihomo 也能充当内网网关。

## 2. 范围

**In scope（v1）**
- `tun` 开关：建立宿主 TUN + 双向包面桥接 + 生命周期管理。
- `tun-routes`：静态前缀列表 → 本 fork 的 `ensurePinnedRoute` 显式安装（Linux 带 metric，darwin takeover）。
- `no_tun` 条件化：`tun: true` 时不再强制 `no_tun = true`，改为显式 `no_tun = false`。
- 单测（不依赖特权）+ 实验室 E2E 验收。

**Out of scope（v1，明确不做）**
- 运行期动态增删路由（跟随规则集 / peer 广告）。理由：mihomo 自己对 TUN 路由表也是"建时确定、
  配置变更时重建"（见 本目录 `README.md` 与 `listener/sing_tun/server.go`）。
- 客户端侧自动路由管理（B 方案的动态部分）。
- Windows 专项验证（sing-tun 支持 wintun，但本版本不承诺）。
- DNS：不写代码，复用 `et://` + `nameserver-policy`（见第 6 节）。

## 3. 契约

### 3.1 新增出站选项

| 选项 | 类型 | 默认 | 语义 |
| --- | --- | --- | --- |
| `tun` | bool | `false` | 建立宿主 TUN 设备并接上包面。`false` 时行为与今天**完全一致**（回归红线）。 |
| `tun-routes` | []CIDR | 空 | pin 进这块 TUN 的前缀列表，例如 `["10.0.0.0/24"]`。空表示不装任何路由（家侧网关场景无需路由）。 |
| `tun-route-metric` | int | auto（Linux: `1000+overlay IPv4 末字节`） | Linux 上本实例 overlay/pinned 路由的 metric；显式正整数覆盖 auto，0/省略=auto。darwin 无 metric 语义，仅显式设置时 warn，行为保持 takeover。 |

复用既有选项：

- `ipv4`：TUN 设备地址。**`tun: true` 时可省略** —— 省略 = guest 用 DHCP 自动分配 overlay
  地址（`dhcp = true` 由渲染自动写入），host 在 `Start` 后读取 `ShowNodeInfo().Ipv4Addr`
  并跟随；地址迁移时热替换 TUN（见 §3.4）。显式设置时必须是 IPv4 CIDR，构造期解析,
  **不新增 RPC/等待**。`dhcp: true` 与静态 `ipv4` 互斥：guest 对 DHCP 管理的 family 会
  忽略静态地址，TUN 会静默用错地址。
- `mtu`：设备 MTU，默认 1380。

### 3.2 生成的 TOML

| 条件 | `[flags]` 输出 |
| --- | --- |
| `tun: false` | `no_tun = true`（现有行为，含覆盖用户写入的值） |
| `tun: true` | `no_tun = false`（新增：覆盖 `true`，缺失时注入） |

`bind_device = false` 两条路径都保持强制。

### 3.3 设备参数

| 参数 | 值 | 依据 |
| --- | --- | --- |
| `Name` | `sing-tun` 自动命名（前缀 `easytier`），避免与 mihomo 自己的 TUN 撞名 | `listener/sing_tun/tun_name_*.go` 同类做法 |
| `Inet4Address` | `[ipv4]` 的主机地址 + **/32**（Linux 与 darwin 一致） | Linux 若配 /24 会派生 proto kernel metric 0 路由，压过同机其他实例的显式 metric；/32 后由本 fork 显式装网段路由。 |
| `MTU` | `mtu`（默认 1380） | 官方范例 `tunMTU = 1380` |
| `AutoRoute` | `false` | 官方范例；绝不抢默认路由 |
| `StrictRoute` | `false` | 同上 |
| `GSO` | `false` | 官方范例 |
| `Inet4RouteAddress` | `tun-routes` | AutoRoute=false 时无消费者，**不依赖**；由 `ensurePinnedRoute` 显式安装 |
| `InterfaceMonitor` | v1 用 no-op stub（与官方范例一致）；后续如需接口变化维护，复用 `tun.NewDefaultInterfaceMonitor` | YAGNI |

### 3.4 生命周期与错误

1. `instance.Start()` 成功后：
   - 静态 `ipv4`：构造期已解析 → 直接建 TUN（与以前一致，无 RPC/等待）；
   - 无静态 `ipv4`（DHCP）：先轮询 `ShowNodeInfo().Ipv4Addr`（250ms，deadline 15s；
     纯 bootstrap 实测 ~2-3s）拿到 guest 实际前缀，再建 egress/TUN。
2. 循环：`device.Read` → `instance.SendPacket`；`instance.ReceivePacket` → `device.Write`。
   两者都在出站 `ctx` 取消时干净退出（与包面 API 的 context 语义一致）。
3. 静态 `ipv4` 非法：**构造期返回明确错误**，不建设备、不 panic；`dhcp: true` 与静态
   `ipv4` 同时出现也拒绝（见 §3.1）。
4. DHCP 地址迁移（bootstrap → peer 子网、DHCP 冲突重分配）：`serve()` 每 2s 对账；
   地址变化时 **new-before-old 热替换** TUN/egress（先建新设备+路由、发布新 egress、
   在锁内交换、再关旧 bridge），**不重启实例**；替换失败返回原因，由既有 `loop()` 的
   shutdown+backoff 自愈。
5. TUN 创建失败（无 `root`/`CAP_NET_ADMIN`）：返回可读错误（含"需要提升权限"提示），
   并保证 `shutdown` 不泄漏设备/goroutine。
6. `Close()`/`shutdown()`：取消 ctx → 等循环退出 → 关闭设备（幂等）。
7. exec 式重启（controller `POST /restart`）：`executor.Shutdown()` 先经
   `tunnel.CloseProxies()` 关闭全部出站（含本桥）**再** `syscall.Exec`；设备在 exec 前销毁，
   新进程不再继承旧 utun fd，也不依赖“陈旧 fd 清理”。

## 4. 验收标准（可执行）

| 编号 | 判据 | 手段 |
| --- | --- | --- |
| AC1 | `go build -tags with_gvisor ./...` 通过 | CI/本地 |
| AC2 | `tun: false` → TOML 含 `no_tun = true`；`tun: true` → 含 `no_tun = false` | `component/easytier/toml_test.go` |
| AC3 | `tun: true` + `ipv4` 缺失 → 构造成功，TOML 含 `dhcp = true` / `no_tun = false`；显式非法 ipv4、`dhcp:true`+ipv4、非法 `tun-route-metric` 仍报错 | `adapter/outbound/easytier_tun_test.go` |
| AC4 | 包面桥接两方向 + ctx 取消干净退出（假设备 + 假实例） | 新增单测 |
| AC5 | E2E：家侧 mihomo（`tun: true`，发布 `proxy-networks`）+ 本机 Clash → **TCP 20MB SHA-256 一致** | 实验室 |
| AC6 | E2E：同拓扑 **UDP 40 包 0 丢包** | 实验室 |
| AC7 | E2E：**`ping` 内网另一台机器成功**（no-TUN 做不到的 ICMP） | 实验室 |
| AC8 | DHCP：等地址（空/错误→地址、超时、取消）+ 地址迁移热替换（root 集成，new-before-old 无泄漏） | `easytier_tun_address_test.go` + `easytier_tun_dhcp_integration_test.go`（root） |
| AC9 | `POST /restart` 前关闭 outbound：每次 exec 前每个 proxy 恰好 Close 一次（含 Close 报错者），exec 不被阻断 | `hub/route/restart_close_test.go` |
| AC10 | 连续 3 次 `POST /restart` 后 `ifconfig -l` 的 utun 集合不变；日志无 `held by`/`closed stale`；overlay 地址不漂移 | 真机（root） |

## 5. 复用清单（不新写的部分）

| 能力 | 来源 |
| --- | --- |
| 路由安装 | `ensureOverlayRoute`/`ensurePinnedRoute`（本 fork，Linux metric + darwin takeover） |
| 设备创建 | `tun.New`（sing-tun，已是依赖） |
| 包面 | `corehost.Instance.SendPacket/ReceivePacket` |
| 命名 | `listener/sing_tun/tun_name_*.go` 同类做法 |
| 重建模式（将来） | `listener/listener.go:498 ReCreateTun` |
| 规则集→CIDR（将来） | `listener/sing_tun/server.go` 的 `ruleUpdateCallback`/`ToIpCidr` |
| DNS | `et://`（`config/config.go:1255`）+ 出站已注册（`adapter/outbound/easytier.go:163`） |

## 6. DNS 使用方式（文档级，零代码）

```yaml
dns:
  nameserver-policy:
    "et.net.": "et://home-overlay"        # overlay 节点名（A/PTR）
    "+.home.lan": ["10.0.0.1"]            # 家里 DNS，查询经规则/路由到达
  respect-rules: true
  proxy-server-nameserver: ["223.5.5.5"]  # respect-rules 必填，否则启动报错
```

**不要把 53 流量 pin 进这块 TUN**：`dns-hijack` 只作用于 mihomo 自己的 TUN 入站，进 easytier TUN
的 DNS 不会被劫持，会丢掉 fake-ip/域名分流。

## 7. 风险与未验证项

| 项 | 说明 | 处置 |
| --- | --- | --- |
| ~~未验证~~ **已封口** | spike 里 packet 面只出现控制面包，曾怀疑 guest 需要宿主环境快照 `platform.Services.Snapshot` | E2E 实测：接上真 TUN 设备后**业务包确实走 packet 面**（AC5/AC6/AC7 全过），**不需要 Snapshot**。原因：没有设备时 guest 无处投递，有设备后按包面转发 |
| 权限 | TUN 需 root/CAP_NET_ADMIN | 文档说明；家侧容器需 `NET_ADMIN` + `/dev/net/tun` |
| 转发与 NAT | TUN 模式让家侧成为真路由器：内网主机看到的是 overlay 源地址，回包必须能被 NAT 回 | 家侧需 `net.ipv4.ip_forward=1`（容器用 `--sysctl` 注入，`/proc/sys` 在容器内只读）+ `MASQUERADE` |
| 平台 | macOS utun / Linux tun | sing-tun 已覆盖；本机 macOS + 容器 Linux 双端实测 |
| 与 mihomo TUN 共存 | 两块 TUN | 见本目录 `README.md`：建时确定 + 最长前缀匹配，不抢默认路由 |
| 上游冲突 | `toml.go` 未改；`easytier.go` +46 行、stub +3 行，均带 `// FORK:` | 新增代码集中在 `component/easytier/tun_*.go` |

## 8. E2E 实测结果（2026-10-01，Docker 实验室）

拓扑：`本机 Clash 客户端（easytier 出站，无 TUN）` → overlay → `家侧 mihomo（tun: true，发布 172.32.0.0/24）` → 内网目标 `172.32.0.2`。
家侧容器：`--cap-add NET_ADMIN --cap-add NET_RAW --device /dev/net/tun --sysctl net.ipv4.ip_forward=1`，
启动后设备为 `easytier0 10.144.0.2/24`，日志 `[EasyTier](et-gateway) tun mode enabled on 10.144.0.2/24`。

| 编号 | 判据 | 实测 |
| --- | --- | --- |
| AC5 | TCP 20MB SHA-256 一致 | ✅ `200`，`20971520` 字节，0.49–0.61s（34.5–42.5 MB/s），两侧 SHA-256 相同（`3df6dca6…`） |
| AC6 | UDP 40 包 0 丢包 | ✅ `sent=40 recv=40 loss=0%`（800B/包，经家侧 TUN 送达内网目标并回包） |
| AC7 | `ping` 内网机器通 | ✅ 3/3 通（0.9–6.8 ms）；**对照组**：家侧 `FORWARD DROP` → 100% 丢包，恢复 `ACCEPT` → 2/2 通，证明流量穿家侧 TUN 而非绕行 |

对比：同一拓扑走 hysteria2 绕行时 1MB 下载卡在 ~122KB；TUN 模式下 20MB 仅 0.61s。

**复现**：早期随仓库提供的 `probe.sh` / `socks5-udp-probe.py` 已在 `df1a7525` 删除；
AC5–AC7 的读数来自当时工具，现由 `component/easytier/tun_bridge_test.go` 的单元/集成测试覆盖。


**踩过的两个测量陷阱**（会让 UDP 结论假失败，务必先排除）：

1. Docker 只发布 TCP 端口（`-p x:y/tcp`）时 UDP 根本进不去 → 必须 `-p x:y/udp`；
2. SOCKS5 的 UDP 中继地址可能是容器内网 IP → 用 `--relay <可路由地址>` 覆盖。

## 9. 入向/出向接缝的判据（2026-10-13 两容器实验台实测修正 ✓✓）

### 9.1 现象与定位过程（每一环都有读数）

**借出口一侧永远拿不到 SYN-ACK**：`家侧 → 本机出口` 一律 504/超时。用两容器实验台
（`et-exit` 出口节点 + `et-borrow` 借出口，同一 docker 网络、独立 overlay 网络名）逐层读出来的链条：

| 层 | 读数 | 结论 |
| --- | --- | --- |
| 注入（fork） | `proto6 10.145.0.201:53560 -> 10.145.0.200:9090 flags=0x02 ip_sum=true l4_sum=true` + `inject ok=true` | 包合法、投喂成功 ✓ |
| gVisor 计数器（反射取 `*stack.Stack` 读 `Stats()`） | `nicRx+1 ipRx+1 ipValid+1 ipDelivered+1 tcpValid+1` | 进栈、本机交付、TCP 层收到 ✓ |
| sing-tun 转发器（临时给 `stack_gvisor_tcp.go` 加日志） | `HandlePacket` ✓ → `Forward ENTER` **之后再无输出** | ★ 卡在 `performHandshake`（`accept.go:317` `<-notifyCh`，等三次握手完成）✗ |
| 原因 | 把 `accept_local=1`（用 `--sysctl net.ipv4.conf.default.accept_local=1` 注入，容器内 `/proc/sys` **只读**，直接 echo 会静默失败 ✓） | 立刻全通 ⇒ 卡点是内核丢了 SYN-ACK ✗ |

**内核为什么丢**：出口栈的 SYN-ACK（源 = 本机 overlay 地址 `10.145.0.200`，配在 `easytier0` 上）
被写进 **mihomo 自己的 TUN 设备**，内核从 `Meta` 口收到"源地址是本机地址"的包 ⇒
`__fib_validate_source()` 判 martian 源丢弃（`accept_local=0` 是默认值）；macOS 上即使不判 martian，
也还要 `net.inet.ip.forwarding=1` 才转发 ✗。⇒ **两个平台都不能依赖内核，这条缝必须自己接。**

### 9.2 修正后的两条缝（`component/easytier/tun_egress*.go` + `tun_bridge.go`）

| 方向 | 判据 | 为什么 |
| --- | --- | --- |
| 出向（宿主栈 → guest） | `dst ∈ overlay 网段 ∧ dst ≠ 本机` ⇒ **交回 guest**；其余 → 设备 | 对端的回包必须走 overlay；写设备会被内核丢（martian / 不转发）⇒ 对端永远收不到 SYN-ACK |
| 入向（guest → 宿主） | `dst ∈ overlay 网段`（含本机）⇒ **设备**；不在网段内 ⇒ 投喂 mihomo 的栈 | 网段内的包属于**内核**：本机服务与 **EasyTier 自己的数据面监听口**都在宿主侧；投喂它们会让 mihomo 把数据面握手当新连接再拨一次（实测借出口 ⇒ 503），并让内核发起的 flow 收到 vswitch 回的 RST |

出向的落点是 NIC 的 queueing discipline（`nic.writeRawPacket` 唯一出口缝，gVisor `stack/nic.go:433`）：
darwin 上 sing-tun 已塞了 `fifo` qdisc（我们包在它外面 ✓），linux 上补等价实现 ✓ —— 平台无关。
取包必须用 `pkt.AsSlices()`（整包），**不能**用 `NetworkHeader().Slice()`（它只有 20 字节 IP 头 ⇒ 截断）。

### 9.3 实验室复验（`ip_forward=0` **且** `accept_local=0`，即 macOS 默认形态）

| 判据 | 修正前 | 修正后 |
| --- | --- | --- |
| 对端 → 本机服务（`wget http://10.145.0.200:9090/version`） | 超时 ✗ | `{"meta":true,...}` ✓ |
| 对端 → 经本机出网（`/proxies/et-exit-node/delay?url=http://223.5.5.5/`） | 503/504 ✗ | **`{"delay":31}`** ✓✓ |
| 对端容器内仪器的自检（DIRECT delay） | ✓ | ✓ |

**⇒ 全程零内核协助**（不需要 `ip_forward`、不需要 `accept_local`、不需要 MASQUERADE）——
这正是"只装 clash 就能用"的要求。第 7 节"转发与 NAT"那一行的历史结论（家侧需
`net.ipv4.ip_forward=1` + `MASQUERADE`）**只对 native 核成立**；WASI 核走本文这两条缝。
