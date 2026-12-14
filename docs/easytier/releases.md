# 发布记录（镜像 tag ↔ 内核版本）

> 只有本 fork 的镜像/内核可用：上游内核会静默忽略 `tun: true`。
> 家侧与出口用同一镜像；升级见 `ops-sop.md`。
> 下文命令中的部署目录/容器名写的是本机示例，换机器时按实际替换。

## v1.19.35-fa.1214（2026-12-14）

构建：tag `v1.19.35-fa.1214` → run `49245341259`（全部 jobs success，12 个资产）；
`Prerelease-Alpha` 同步：workflow_dispatch run `49244899291`（version 输入
`v1.19.35-fa.1214`，同时刷新 version.txt 与资产）。

本版包含：

- 上游 `v1.19.35` 合并（merge `e963788c`）；#3400 `drainHostPackets` 与 fork TUN bridge
  的裁决：仅 `!Tun` 时启动 drain，`Tun` 由 TUN bridge 独占 ReceivePacket。
- easytier-go pin `a5793eb8 → f16ab65b`（含 #2932 版本化 host env 更新）；wasm 重建
  sha256 `5cd70820ed7b88d9dd7e22895b307be889b8d6f84586f133d2500c2208cf6a7c`、schema
  `0dc10b68eb69f21459fe15c75b2303dd23cc312126667a7f6ec94c2c514c9a93`、commit
  `f16ab65b325728aaa216937b005c1fa520317346`；provenance 改由 setup 脚本按 SHA256SUMS
  确定性写入（删除 provenance.patch）。
- 解释器补丁迁至 `internal/engine/compile.go`（唯一创建点，无 compilation cache）；
  删除永不执行的 vendored route-learning Skip 测试，缺口写进 `third_party/README.md`。
- 新增 `TestUpdateEnvironmentAfterCloseIsRejected` 固定「先停 watcher 再关实例」契约。

产物核验（2026-12-14）：tag release 12 个资产（darwin-arm64 / linux-amd64-v3 / linux-arm64 /
windows-amd64 / android + 各包）；`mihomo-darwin-arm64-v1.19.35-fa.1214.gz` 解压后
`-v` = `Mihomo Meta v1.19.35-fa.1214 darwin arm64`；`Prerelease-Alpha/version.txt` =
`v1.19.35-fa.1214`，该通道 darwin 资产 `-v` 一致。

已知问题：f16ab65b + 解释器下 `tests/host_dataplane_test.go` 的 post-Close drain 偶发
stall（现象/对照读数/影响见 `third_party/README.md` Known issue）；真机验收尚未做。
发布时 fork Actions 曾被 GitHub 临时停用，恢复后重推 tag 才触发构建（详见见
`third_party/README.md` 与工作区 checklist 2026-12-14 记录）。

## v1.19.32-fa.1030（内核 `1.10.0-fa.1030`，2026-10-27）

构建：run `40477853855`（repo `iuin8/mihomo`，ref `fa/trunk`，head `1896ea57`）。

本版包含：

- 上游 #2754 Rust guest 侧 TCP teardown 同步（详见下一节）
- **F-02 headroom 回归修复**：`autoReleaseConn`/`autoReleasePacketConn` 暴露
  `UpstreamWriter/Reader`，避免 TUN 读缓冲无 front headroom 导致 shadowsocks2
  `ExtendHeader(18)` panic；`CloseWrite` 经 `N.UnwrapWriter` 到真实链路，fallback 语义明确。

真机验收（2026-10-27，移动网）：本机/家侧均 fa.1030；20 次 `<PUBLIC_TARGET>`
20/20 200；家侧 19 TIME-WAIT / 0 ESTAB，65s 后 0；无 Close/panic；gateway healthy/restarts=0。

## 2026-10-27 · 同步上游 #2754（Rust TCP teardown）

上游 #2754 已由维护者以 **Rust guest 侧生命周期**合并（merge `34631908`，PR head `b661721a`）：

- Close 不等待 FIN 握手；socket/flow/stack lease 交给 reactor，负责 FIN 重传、对端 FIN/ACK、TIME-WAIT（60s 兜底）
- 排空未读入向数据，避免接收窗口堵住对端 FIN
- 不保留“整个 guest command loop 卡死时 2.5s Close 上界”

本 fork 同步：

- pin `github.com/easytier/easytier/easytier-go` →
  `v0.0.0-20261202073459-dabc0e1d9f81`（iuin8/EasyTier `phase2/dynamic-env-core` `dabc0e1d`）
- **删除** `third_party/easytier-go-fin-on-close.patch`、`easytier-go-wasm-provenance.patch`、
  `third_party/easytier-go-wasi/`；**不再直接使用上游 `internal/artifact`**（其 provenance 指向
  不可达的 `5f1eaa7c`），改用下面的 fork-owned 重编产物
- 保留 fork 补丁：interpreter、host-misc、patch-config
- wasm 由 pin `dabc0e1d` 的 fork 源码重编：
  Commit `dabc0e1d…` / SHA256 `a5e8e77e…`；fork-owned `third_party/easytier-go-artifact/`
  固定 commit/sha/schema，并由 setup 断言关键 ABI、无 ring 导入
- 验证：`go test ./component/easytier ./adapter/outbound` PASS；`go build ./...` PASS；
  `third_party/easytier-go/tests` 的 TCP/UDP 数据面测试 PASS

已随 `fa.1030` 发布；真机验收见上节。

## v1.19.32-fa.1028（内核 `1.10.0-fa.1028`，2026-10-25）

构建：run `40155504062`（repo `iuin8/mihomo`，ref `fa/trunk`，head `8a923ce1`）→
manifest `sha256:a55fc0030bf85cc96b619b4d4c6510a472e2711e3d872ce4b567a06851dfac23`。

**与 fa.1027 的 guest 差量**（wasm 由 EasyTier `88005748` 构建，sha256 `b05e6174…`）。
在 EasyTier fork 仓执行 `git log --oneline 5af90471..88005748`，共 **5 个提交**：

- `88005748` 本 fork / 上游 PR #2734：wasi 声明 smoltcp 栈 + guest 去掉 ring
- `54f2850d` #2738 test(connector): wait for reply route in foreign network direct connect
- `e307dadb` #2733 fix(connectivity): advertise shared-node running listeners
- `318a0b06` #2710 fix(gateway): make port-forward reload preserve live listeners
- `c7e636f9` #2731 fix(udp): keep native UDP bindings exclusive by default

**宿主侧（同一内核）**：

- `streamConn.Close` 先有界 `shutdown_write` 再释放 ⇒ 出口能收到 FIN/EOF
- 节点级 `log-level` 经 `Host.SetLogLevel` 透传到 guest
- wasm provenance 由 `go generate` 重算，并加三方一致断言（artifact / proto / SHA256SUMS）

**生产口径**：只按"只内网"发布（出口只公告内网网段）；全出口仍是实验特性（`#1b` 未定性），
见 `feature-matrix.md`，在内存问题定性前不用于生产。

**家侧验收（2026-10-25 11:03）**：`start failed=0` · `announced=1` · `peer_added=2` ·
`purpose=4` ×10 · `accepted for proxy` ×4
（debug 窗口内、由本侧 2 次内网请求触发的计数；不是容量/SLA 指标）。
本侧内网探针按 `local-state/probes.conf` 的期望码通过（本次 403/200）。

**发布后 soak（2026-10-25 11:05–11:11，只内网、无操作）**：`RestartCount` 恒为 0；RSS 637–677 MiB（7 次采样，无爬升）。

**升级 / 回滚（照做即可）**：

```bash
cd <家侧部署目录>            # 本机示例：/data/docker/mihomo/easytier-gateway
# 0) 备份（回滚时要连 .env 与 gateway.yaml 一起恢复，不只换 tag）
cp -p .env .env.bak-$(date +%Y%m%d-%H%M%S)
cp -p gateway.yaml gateway.yaml.bak-$(date +%Y%m%d-%H%M%S)

# 1) 升级：pull 与 up 都要带上新 tag，否则 pull 拉的是旧 tag
GW_TAG=v1.19.32-fa.1028 docker compose pull
GW_TAG=v1.19.32-fa.1028 docker compose up -d --pull always

# 2) 升级后自证
docker exec mihomo-gateway /usr/local/bin/mihomo -v        # 期望 1.10.0-fa.1028
docker logs mihomo-gateway 2>&1 | grep -c "start failed" || true   # 期望 0

# 3) 回滚（tag 与配置一起回）
GW_TAG=v1.19.32-fa.1027 docker compose up -d
#    并恢复 .env 与 gateway.yaml 备份（升级期间可能改过 log-level 等）
```

本机内核升级/回滚：

```bash
sudo -n et-apply core-upgrade    # 取最新发布 → 校验 → 备份 → 装 → 重启 → 按版本核对
sudo -n et-apply core-rollback   # 回滚到上一份内核备份
```

## v1.19.32-fa.1027（内核 `1.10.0-fa.1027`，2026-10-21）

- 首次离网验收通过（终端 404/200 + 无缓存浏览器标题）
- 出口侧证据：`syn received` / `accepted for proxy` / `purpose=4` / `expired=0`
- wasm sha256 `b542ef04…`（EasyTier **`5af90471`** + smoltcp 能力补丁）

## 2026-10-25 · `ssh-system` 移出 trunk

`ssh-system`（约 2000 行，fork-only，与 easytier 产品无关）已从 `fa/trunk` 删除，
历史保留在 `archive/ssh-system` 分支（起点 `d9cc800f`）。删除后 `adapter/outbound/ssh.go`
回到基线，`go build ./...` 与 `go test ./...`（58 包）全绿；`use-system-socks` /
`ssh-user` / `ssh-flags` / `system-socks-port` / `ssh-config-path` 不再支持。
