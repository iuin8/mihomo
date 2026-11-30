> ✅ 已发布：本文已整理为上游 issue
> https://github.com/clash-verge-rev/clash-verge-service-ipc/issues/83
> （两个可观测性缺口：1 秒 SIGTERM→SIGKILL 且服务自身日志被 launchd 丢弃；内核日志 64KB/500ms 缓冲）

# Draft upstream issue: easytier outbound takes down the core in macOS service mode

> 目标仓库：`MetaCubeX/mihomo`（内核侧）/ `clash-verge-rev/clash-verge-rev`（服务侧）
> 本地分支：`fa/easytier-tun`，相关背景见 `docs/easytier/ops-sop.md` 的故障模式与 `feature-matrix.md`

## Summary

On macOS, with Clash Verge Rev running its core through the privileged service
(`verge-mihomo-alpha -d <service runtime> -f <config>`), **the first connection
that actually traverses an `easytier` outbound takes the core down about 3 s
later**. The process is SIGKILLed, no crash report is written for our
(interpreter) build, and the service's own log records
`Killed by OOM killer or admin (SIGKILL) (code: None)`.

The same core binary, with the same outbound, is stable in every user-mode
configuration we could construct.

## Environment

* macOS 15 (arm64), Clash Verge Rev 2.5.6 with the privileged service installed
  (service bundle uptime hours; it never restarted during the failures).
* Core: fork build `CGO_ENABLED=0 -tags with_gvisor`, Go 1.26.8, alpha channel
  (vendored `easytier-go` with `wazero.NewRuntimeConfigInterpreter()` — see the
  interpreter note below).
* TUN enabled (`stack: gvisor`, `auto-route: true`, `auto-detect-interface: true`,
  `dns-hijack: ['any:53']`, `route-exclude-address: [<rendezvous>/32]`), mixed
  port 7897.
* Outbound under test: `type: easytier` with `peers: [tcp://<rendezvous>:11010]`,
  `no-listener: true`, `disable-p2p: true`, `interface-name: en0`.
  > `disable-p2p: true` 在这里只是**当时的故障现场条件**（用来排除打洞干扰），
  > **不是修复手段** ✗ —— 修复已落在源码侧；生产配置不要靠关 P2P 绕过 ✗。

## Reproduction (minimum)

1. Put an `easytier` outbound in the profile and a rule that routes a test
   subnet to it, e.g. `IP-CIDR,10.0.99.0/24,et-direct`.
2. Apply the config; the core starts, the instance reaches
   `[EasyTier](et-direct) instance <id> running`.
3. Send one connection through it: `curl --noproxy '*' http://10.0.99.1/`.
4. Within ~3 s the core's pid changes (service restart) and the app log shows
   `service restarted the core (N restarts so far); last exit: Killed by OOM
   killer or admin (SIGKILL) (code: None)`.

`GET /proxies/et-direct/delay?...` through the core's own API reproduces it
identically, so it is not specific to the traffic path.

## What it is NOT (all measured)

| Hypothesis | Measurement |
| --- | --- |
| OOM | RSS peaks at ~174 MB when killed; the same build reaches 259 MB and survives elsewhere. No jetsam entries. |
| Panic in the core | No `panic`/`fatal error`/`goroutine` dump in the core's captured stdout/stderr. |
| JIT / code signing | Interpreter build used; crash reports stay frozen (the JIT build produces `CODESIGNING/Invalid Page` SIGKILLs instead — a separate, understood failure). |
| launchd resource limits | Installed service plist has no `SoftResourceLimits`/`HardResourceLimits`. |
| Core API stalls | Five endpoints polled every 0.25 s across the trigger: max 0.05 s, failures only once the process is gone. |
| Delay-path specifics | Traffic path kills too. |
| The desktop app | Enabled `app_log_level: debug`: the app logs no recovery/restart decision before or at the kill; it only observes a broken IPC connection (`hyper::Error(Shutdown, Os { code: 57, ... })`) and then reads the death from the service. |
| Instance merely running | With a prewarmed instance (`running`), the core is stable for 7+ minutes and dozens of service `/status` polls; only an actual connection through the overlay triggers the kill. |

## What it IS

* Trigger: the first connection that traverses the overlay (both entry points).
* Actor: the privileged service (root, long-lived, the only component that both
  owns the child and reports `SIGKILL`). Its own logging is compiled off
  (`ENABLE_LOGGING = false`), and its IPC requires signed requests, so its
  decision path is not observable from outside.
* Scope: only when the core runs under the service **with TUN + auto-route**.
  The identical build and config are fine as a root process without TUN, and as
  a root process with a TUN device as long as `auto-route: false`.

## Workaround in production here

Run the same overlay in a **separate, user-mode mihomo** and consume it from the
service-mode core through a `socks5` outbound (rules for the home subnets point
at that group). That path has been stable for hours, carries TCP and UDP, and
needs no changes to the service or the OS. Cost: one extra background process
(and ICMP is not carried by SOCKS5).

## Ask

Confirm whether the service intentionally stops the core in response to some
observation (and if so, which one), or whether the core is dying on its own
before the service notices. If it is the former, the decision needs a log line
and a tolerance knob; if the latter, we can instrument the easytier/WASI host
path further on request.

## Decisive follow-up: no graceful stop is attempted

Reading the core's own `/logs` stream (no root needed: `curl -N --unix-socket
/var/run/clash-verge-service/users/<uid>/verge-mihomo.sock 'http://localhost/logs?level=info'`)
while triggering the connection shows the stream working normally and then
**no shutdown output at all** - not the signal line, not a single cleanup step.
The process is replaced ~3s after the first connection traverses the overlay.

So the supervisor does not ask the core to stop and then escalate; it kills
outright. SIGKILL cannot be caught, which means the core side has no remedy left:
only the supervisor's reason can be fixed. That reason is currently unobservable
(its logging is compiled off, and its IPC rejects unsigned requests), so the
next step would be a locally built helper with `ENABLE_LOGGING` enabled and the
protocol version matched to the installed app.

## The supervisor's tool, from its own source

`clash-verge-rev/clash-verge-service-ipc` (the crate whose symbols are in the
installed helper - verified with `strings` on
`/Library/PrivilegedHelperTools/.../clash-verge-service`, version 2.7.4) has in
`src/core/process.rs`:

```rust
warn!("Terminating process {}", pid);
kill(pid, SIGTERM);
for _ in 0..10 { if !alive { return } sleep(100ms) }
warn!("Process {} did not exit, sending SIGKILL", pid);
kill(pid, SIGKILL);
```

So the grace period is exactly one second, and the escalation is unconditional.
`stop_core()` is reached from five places in `src/core/server.rs`: the owner
start transition (`stop_previous_core`), an owner-rollback, the explicit stop
command, service shutdown, and a start failure. `manager.rs`'s watchdog is not
one of them - it only observes `child.wait()` and restarts.

This also explains the empty core log: the core writes its log synchronously into
a pipe held by the supervisor, so a full pipe blocks the signal handler before it
can record anything. The fork now starts its own grace watchdog before that first
write and keeps its budget (700ms) inside the supervisor's one second, so the core
exits as stopped rather than killed.

What remains unobservable is *which* of those five paths runs here: the
supervisor's own `info!/warn!` messages go to log4rs, which is compiled off
(`ENABLE_LOGGING = false`), while only the core's stdout is written to the log
files. Answering it needs a locally built helper with logging enabled, and since
the app verifies the installed helper's digest (`service_sha256` /
`digest_mismatch`), that means touching both repositories.

## Current status (2026-10-02, after the investigation closed)

The kills stopped reproducing after the privileged service was **reinstalled**
(the app's "reinstall service" flow), and the in-core easytier path now runs
verbatim from upstream's v1.19.32 implementation (this fork's branch
`fa/easytier-v1.19.32`) in the same service-mode core for tens of minutes with
zero restarts, zero crash reports and a flat RSS. Every observation of a kill had
been accompanied by `service owner status was unreadable` /
`owner recovery (TransportFailure)` churn in the app log, and one of the service's
five `stop_core()` call sites is an owner rollback - so the working hypothesis is
that those SIGKILLs were an artifact of an owner-generation state left behind by
repeatedly swapping the core under a running service, not of the overlay itself.

What is still worth fixing upstream, independent of that hypothesis:

* `stop_core()` reaches `terminate_process_inner`, which sends SIGTERM and then,
  after exactly ten 100 ms polls, SIGKILLs unconditionally - with no log of its
  own (the service's `info!/warn!` go to stdout, and launchd discards a daemon's
  stdout when the plist has no StandardOutPath). A one-second grace with no
  observable trace makes this class of failure very hard to attribute from
  outside, which cost this investigation many hours.
* The core's own log is written through a 64 KB / 500 ms buffered writer, so its
  last lines before a hard kill can be lost even when the core did log them.

## Update 2026-11-30 — regression closed: JIT + hardened runtime; interpreter build is the fix

- **Symptom**: 11 crash reports 16:08–16:16 local time, all with
  `EXC_BAD_ACCESS` / `SIGKILL (Code Signature Invalid)` / `termination: CODESIGNING/Invalid Page`.
  The fault PC is always inside an `Untagged [16K] r-x/rwx` page (region start + 0x4d0), i.e. wazero's
  JIT code. The service log misleadingly says "Killed by OOM killer or admin (SIGKILL)".
- **What crashed was not the released core**: `/version` was `Prerelease-Alpha`, i.e. a local `go build`
  without `-X constant.Version=…`. The Prerelease-Alpha release asset and the app-bundled core
  (`1.10.0-fa.1030`, built from `fa/trunk` at `fa1d63db`, run 40659384650) are interpreter builds:
  starting the ET instance and reading `vmmap` shows no anonymous executable pages.
- **Differential proof**: same source (`fa/v1.19.34-fa.0`, `cd9cdf59`), both `codesign --options runtime`,
  only `newRuntime()`'s config differs. JIT variant: first overlay request ⇒ SIGKILL, crash report matches
  the service reports field-for-field. Interpreter variant: 6/6 real requests through `et-lan` returned 403,
  process alive, no new crashers.
- **Fix in service**: installed the released `1.10.0-fa.1030` (CVR's alpha core upgrade). Service-mode real
  `et-lan` traffic 6/6 returned 403, core pid stayed constant, `.ips` count stayed 11, restart counter stayed 10.
- **Regression guard**: `.github/workflows/build.yml` now refuses to build unless every wazero runtime
  creation point in `third_party/easytier-go` is `NewRuntimeConfigInterpreter` (negative control verified).
  Pushed to `fa/trunk` (`be4a74a8`), `fa/v1.19.33-fa.0` (`7fc97031`), `fa/v1.19.34-fa.0` (`edc9df59`).
  `et-apply`'s `core-upgrade` was also broken (fetch helpers removed in `55d4690d`); fixed in `9d3ee8f1`,
  still needs one manual `sudo deploy-et-apply.sh` + `core-upgrade` run to write the pin.
- **Correction to the 2026-10-02 note above**: "not reproducible after reinstalling the service" was a false
  negative — that run used an interpreter build. With a JIT build the kill reproduces 100% on the first
  overlay connection.
- Full evidence/readings/commands: `docs/workspace/reports/2026-11-30-core.md`.
