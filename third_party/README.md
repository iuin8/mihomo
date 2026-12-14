# third_party/ — fork 补丁过的依赖

## 为什么有 `easytier-go/`

`component/easytier` 通过 `github.com/easytier/easytier/easytier-go` 把 EasyTier 以 **WASI guest**（wazero）方式跑在内核里。
该依赖内部在 `internal/engine/compile.go` 的 `newRuntime` 里用 **`wazero.NewRuntimeWithConfig(..., wazero.NewRuntimeConfig().WithCompilationCache(cache))`**
创建运行时 —— 那是 **编译器运行时（JIT）**，且**没有对外注入口子**（`Options` 里没有 runtime 配置）。

macOS 上这会致命：

- 服务模式（特权服务 approval/stage 内核）会给内核副本重签名，签名带上 **hardened runtime** 而**没有 `com.apple.security.cs.allow-jit`**；
- easytier 是 mihomo 里**唯一**使用 JIT 的路径，JIT 生成的可执行页被判定为非法页；
- 结果内核被系统 SIGKILL，崩溃报告为 `EXC_BAD_ACCESS` + `SIGKILL (Code Signature Invalid)` +
  `termination: {namespace: CODESIGNING, indicator: Invalid Page}`，表现为"一碰 easytier 内核就重启"。

所以本 fork 把该依赖的运行时创建改为**解释器运行时**，彻底不生成机器码：

```go
// 原：return wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().WithCompilationCache(cache))
// 现：return wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter())
```

解释器引擎没有 compilation cache（`WithCompilationCache` 只属于编译器引擎），所以补丁同时删掉
`coreCompilation` 的 cache 字段；跨 Host 的 `compileCore` 串行化保留。CI（`.github/workflows/build.yml`）
与 `setup-easytier-interpreter.sh` 都会扫 `third_party/easytier-go` 下所有非 `_test.go` 的
`wazero.NewRuntime(` / `wazero.NewRuntimeWithConfig(` 行，要求每一行都带 `NewRuntimeConfigInterpreter`。

行为差异只在性能：WASI 走解释器会慢一些，但 **TUN 模式下数据面走原生路径**，家里内网吞吐不受影响
（实测：解释器版首次请求含实例懒启动 0.58s，之后 `10.0.0.1` 88ms）。

## 内容

| 文件 | 说明 |
| --- | --- |
| `easytier-go/` | `github.com/easytier/easytier/easytier-go` 的副本，只在下面列出的补丁涉及的文件上与上游不同。`testdata/` 为省体积已删 ⇒ 该依赖自身的 `internal/hostabi` 6 个 conformance 用例（缺 `wasi_socket_guest.wasm`）在 vendored 树里**必然失败**，旧 pin 同样，属既有；补回 testdata 后除下方 Known issue 外其余包全过。 |
| `easytier-go-interpreter.patch` | 解释器运行时（`internal/engine/compile.go` 的 `newRuntime`），见上一节 |
| `easytier-go-patch-config.patch` | 公开 `Instance.PatchConfig`（`internal/host/rpc.go`），让宿主能在实例起来后对账创建期 TOML 里生效不了的字段（见 `component/easytier/proxy_network.go`） |
| `easytier-go-artifact/` | 用 pin 的 EasyTier 源码重编的 guest wasm + `proto/*.proto` 快照 + `SHA256SUMS`（commit/sha/schema）；上游内嵌 artifact 的 provenance 指向旧提交（本次是 `4696140`，落后 HEAD），fork 必须固定自己的 commit/sha/schema。 |
| `setup-easytier-interpreter.sh` | 从模块缓存重新生成 `easytier-go/`，套用 **`third_party/easytier-go-*.patch`**，再安装 `easytier-go-artifact/`（wasm + 按 `SHA256SUMS` 确定性写回两份 `provenance.go`）并断言 sha/commit/schema/关键 ABI/无 ring（依赖升级后跑它）。 |

`easytier-go-host-misc.patch` 已删除：上游 `internal/engine/host.go` 自带 `Options.LogWriter`（guest stdout/stderr 已经接到
mihomo 日志），唯一剩余的 hunk 是一个自身 `t.Skip` 的 `tests/host_route_learning_test.go` —— vendored 模块是独立 Go module，
mihomo 根 `go test ./...` 不跑它，上游也不跑，等于永不执行的死测试，所以不再携带。
「经中心节点学路由」仍无覆盖：mihomo 自己的两实例集成用例在 `component/easytier/direct_overlay_integration_test.go`，
而它里的 hub 不是中继节点（见该文件头注）。

## ⚠ 改 `easytier-go/` 的**唯一**正确方式

`setup-easytier-interpreter.sh` 会 **`rm -rf` 整棵树**再从模块缓存重建 —— 所以

> **对 `third_party/easytier-go/` 的任何改动，都必须同时写进 `third_party/easytier-go-*.patch`。**
> 没写进补丁 = 下次重建**静默丢失**。

踩过一次：`LogWriter`（commit `4a65b4b6`）当时只改了树、没进补丁，重建后内核的 easytier 日志直接消失，
而编译仍然通过 —— 直到给补丁加上「重建结果 vs 工作树零差异」的核对才暴露。

**写完补丁后必须核对**（这条才是闸门，不要只跑脚本看它没报错）：

```bash
cp -R third_party/easytier-go /tmp/etgo-target      # 先存下正确的那棵树
third_party/setup-easytier-interpreter.sh            # rm -rf + 重建 + 套补丁
diff -ruN /tmp/etgo-target third_party/easytier-go   # 期望**零输出**
```

`go.mod` 里对应：

```
replace github.com/easytier/easytier/easytier-go => ./third_party/easytier-go
```

## 上游升级依赖时

```bash
# 1) 更新 go.mod 里的 require 版本
go get github.com/easytier/easytier/easytier-go@<new-version>
# 2) 重新生成补丁版副本（脚本会从模块缓存取对应版本并套用**全部**补丁）
third_party/setup-easytier-interpreter.sh
# 3) 若某个补丁打不上（报 FAILED / .rej），手工融合到树里，再把它补给回该补丁文件
# 4) 核对：重建结果应与预期树零差异，然后编译
go build -tags with_gvisor -trimpath -ldflags '-w -s'
```

上游若自行提供了运行时选择（例如 `Options` 里加 runtime 配置），应改为走上游接口并删除本目录。

## 升级依赖时怎么重编 artifact

```bash
# 1) Easytier 仓要有目标 commit 的干净 checkout（生成器要求 tracked 改动为 0）
git -C <Easytier> status --porcelain --untracked-files=no   # 期望空
# 2) 从模块源码副本里生成 wasm + proto 绑定 + provenance
cd /tmp/etgo-gen-<sha>            # = <Easytier>/easytier-go 的副本
EASYTIER_SOURCE=<Easytier> go generate ./...
# 3) 把生成物收进 artifact：wasm、9 个 proto/*.proto 快照、SHA256SUMS（commit/sha/schema）
#    sha 用生成树的 internal/artifact/provenance.go，schema 用 proto/provenance.go
# 4) 更新 go.mod pin；third_party/setup-easytier-interpreter.sh 重建 vendor 并做三方一致断言
# 5) 幂等门禁：cp -R third_party/easytier-go /tmp/etgo-target；重跑脚本；diff -ruN 期望零输出
```

本次基线：EasyTier `f16ab65b325728aaa216937b005c1fa520317346`（v1.19.35 时代），
wasm sha `5cd70820ed7b88d9dd7e22895b307be889b8d6f84586f133d2500c2208cf6a7c`，
schema `0dc10b68eb69f21459fe15c75b2303dd23cc312126667a7f6ec94c2c514c9a93`。

⚠️ 上游 `easytier-go/proto/peer_rpc.pb.go` 在 f16ab65b 是**旧绑定**：`#2980` 只改了
`easytier-proto/proto/peer_rpc.proto`（`PeerConnNoiseMsg1Pb.client_static_pubkey = 7`）没重生成绑定。
Guest wasm 已带新 schema，Go 宿主侧不使用该消息（只用 peer_rpc 的枚举与 `GetIpListResponse`），
所以按上游模块原样保留；若将来宿主需要该字段，必须重生成绑定并纳入 artifact。

## Known issue：解释器下 post-Close drain 偶发 stall（2026-12-14 记录）

vendored 模块的 `tests/host_dataplane_test.go::TestTCPCloseWithBlockedWrite` 在 **f16ab65b + 解释器**组合下偶发失败：
客户端 `Close()` 本身正常返回，但服务端把已接收字节排空后要等对端 EOF；偶发超过测试的 10s 截止，
报 `server read after Close = i/o timeout, want EOF`（失败耗时集中在 10.6–10.7s）。插桩读数：排空到
`n=210290–250098 / 262142` 字节时卡住。

对照读数（review-go 复核，2026-12-14）：

- docker `golang:1.27` arm64 **解释器 f16**：13/100 失败（2/10、0/10、1/20、3/10 `--cpus=2`、0/10 `--cpus=1`、7/40）；
- 同容器 **JIT**：上游 artifact 50/50 通过、fork artifact 40/40 通过；
- 旧 pin `a5793eb8` + 解释器：20/20 通过；
- **macOS 全量 `tests` 包 7 次中 2 次复现**（其中一次 `n=241390`）；定向 10/10、`GOMAXPROCS=1` 10/10 通过
  ⇒ 早先"macOS 无复现 / 容器 CPU 限制"的归因不成立，指向 `f16ab65b` 与解释器的组合。

影响评估：`Instance.Close()` 返回成功，失败点只是"Close 后对端读 EOF"偶发超过测试截止；mihomo 生产关闭路径
（watcher 先停 → Close → 释放 TUN/出口）不依赖该测试截止，且 TUN 模式数据面走原生路径，所以**不阻塞本次合并**。

后续动作：

1. 向 EasyTier 上游报该组合下的 post-Close FIN/drain 时序问题（附上面读数）；
2. 若后续版本仍高频复现，评估在 vendored 测试侧放宽该用例 deadline，或只在 Linux 用 JIT、仅 darwin 强制解释器
   （后者会改变 CI 覆盖面，需单独评估）。
