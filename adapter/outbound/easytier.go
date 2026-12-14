//go:build !no_easytier

package outbound

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/metacubex/mihomo/component/dialer"
	"github.com/metacubex/mihomo/component/easytier"
	"github.com/metacubex/mihomo/component/resolver"
	C "github.com/metacubex/mihomo/constant"
	"github.com/metacubex/mihomo/dns"
	"github.com/metacubex/mihomo/log"

	corehost "github.com/easytier/easytier/easytier-go"
	"github.com/easytier/easytier/easytier-go/platform"
)

const (
	easyTierDefaultStateDir = "easytier"
	easyTierInstanceIDFile  = "instance_id"
	easyTierDNSTTL          = 60
	easyTierMinBackoff      = time.Second
	easyTierMaxBackoff      = 30 * time.Second
)

var errEasyTierClosed = errors.New("easytier outbound closed")

type EasyTier struct {
	*Base
	option     EasyTierOption
	configTOML string
	stateDir   string
	instanceID string
	zone       string
	ctx        context.Context
	cancel     context.CancelFunc
	loopOnce   sync.Once
	startMu    sync.Mutex
	closed     bool
	readyCh    chan struct{}
	mu         sync.Mutex
	host       *corehost.Host
	instance   *corehost.Instance
	logLevel   corehost.LogLevel
	unregister func()
	// FORK(easytier-guestlog): 转发 guest 的 stdout/stderr，Close 时冲刷残余
	guestLog *easytier.GuestLogWriter
	// FORK(easytier-tun): TUN 模式资源，见 docs/easytier/tun-mode-spec.md
	tunBridge *easytier.TunBridge
	tunPrefix netip.Prefix
	// FORK(easytier-tun-dhcp): tun:true 且没有静态 ipv4 时，地址由 guest DHCP 分配，
	// host 轮询 ShowNodeInfo 获取并随迁移热替换；静态 ipv4 路径恒为 false（AC4）。
	tunPrefixDynamic bool
	tunRoutes        []netip.Prefix
	// FORK(easytier-tun): 宿主 TUN 栈出向回 overlay 的出口（与 tun 模式无关，见 tun_egress.go）
	overlayEgress easytier.OverlayEgress
	// FORK(easytier-exit-egress): 替对端拨号用的出网口（尊重 dialer-proxy）
	forwardDialer C.Dialer
	// FORK(easytier-lan-announce): 自动 LAN 映射公告（仅 ProxyNetworksAuto 时启用）。
	autoProxy    autoProxyNetworkSettings
	lanAnnouncer *easytier.LANAnnouncer
	envWatcher   *easytier.HostEnvWatcher
}

func NewEasyTier(option EasyTierOption) (*EasyTier, error) {
	logLevel, err := parseEasyTierLogLevel(option.LogLevel)
	if err != nil {
		return nil, err
	}
	configTOML, err := option.structuredConfig().RenderTOML()
	if err != nil {
		return nil, err
	}
	configTOML = easytier.ApplyRequiredFlags(configTOML)
	// FORK(easytier-lan-announce): 规范化/校验自动公告配置（互斥、mapped、周期、最小长度、exclude）。
	var autoProxy autoProxyNetworkSettings
	if autoProxy, err = option.autoProxyNetworkSettings(); err != nil {
		return nil, err
	}
	// FORK(easytier-tun): TUN 模式改为 no_tun=false，并在构造期校验参数（配置错误快速失败）。
	// FORK(easytier-tun-dhcp): 没有静态 ipv4 时不再要求它 —— guest 会用 DHCP 分配
	//（RenderTOML 已渲染 dhcp = true），host TUN 在 Start 后跟随 guest 的实际地址。
	var (
		tunPrefix        netip.Prefix
		tunPrefixDynamic bool
		tunRoutes        []netip.Prefix
	)
	if option.Tun {
		configTOML = easytier.ApplyTunFlags(configTOML)
		// guest 对 DHCP 管理的 family 会忽略静态 ipv4（instance/config.rs 的
		// dhcp_initial_routes_ignore_static_addresses_of_managed_families）⇒
		// 两者同时配置时 host TUN 会静默用错地址，构造期直接拒绝。
		if option.DHCP && strings.TrimSpace(option.IPv4) != "" {
			return nil, fmt.Errorf("easytier: dhcp cannot be combined with ipv4 in tun mode: the guest ignores the static address for a DHCP-managed family")
		}
		if strings.TrimSpace(option.IPv4) != "" {
			if tunPrefix, err = easytier.TunPrefix(option.IPv4); err != nil {
				return nil, err
			}
			if _, err = easytier.ResolveTunRouteMetric(option.TunRouteMetric, tunPrefix); err != nil {
				return nil, err
			}
		} else {
			tunPrefixDynamic = true
			// 地址未知时 metric 的 auto 派生推迟到 prefix 到手（init 的
			// waitGuestTunPrefix）；显式值的范围现在就能校验。
			if err = easytier.ValidateTunRouteMetric(option.TunRouteMetric); err != nil {
				return nil, err
			}
		}
		if tunRoutes, err = easytier.TunRoutes(option.TunRoutes); err != nil {
			return nil, err
		}
	} else if option.TunRouteMetric != 0 {
		return nil, fmt.Errorf("easytier: tun-route-metric requires tun: true")
	} else if strings.TrimSpace(option.IPv4) != "" {
		// FORK(easytier-tun): 不开宿主 TUN 也要知道本节点网段 —— 出向分流（把发往 overlay
		// 对端的回包交回 guest，见 component/easytier/tun_egress.go）靠它判断归属。
		// 这里是**尽力而为**：格式不合法（例如 DHCP 模式）就不分流，绝不因此让出站起不来。
		if prefix, parseErr := easytier.TunPrefix(option.IPv4); parseErr == nil {
			tunPrefix = prefix
		}
	}

	stateDir, safe := safeEasyTierStateDir(option)
	if !safe {
		return nil, C.Path.ErrNotSafePath(stateDir)
	}

	addr := option.NetworkName
	if addr == "" {
		addr = "easytier"
	}
	ctx, cancel := context.WithCancel(context.Background())
	outbound := &EasyTier{
		logLevel: logLevel,
		Base: NewBase(BaseOption{
			Name:         option.Name,
			Addr:         addr,
			Type:         C.EasyTier,
			ProviderName: option.ProviderName,
			UDP:          option.UDP,
			Interface:    option.Interface,
			RoutingMark:  option.RoutingMark,
			Prefer:       option.IPVersion,
		}),
		option:           option,
		configTOML:       configTOML,
		stateDir:         stateDir,
		tunPrefix:        tunPrefix,
		tunPrefixDynamic: tunPrefixDynamic,
		tunRoutes:        tunRoutes,
		autoProxy:        autoProxy,
		zone:             easytier.NormalizeZone(option.TLDDNSZone),
		ctx:              ctx,
		cancel:           cancel,
	}
	// FORK(easytier-exit-egress): 两个出网口 —— 隧道自身直连；**替对端拨号**（ProxyNAT）走 dialer-proxy。
	// 父类 BasicOption.NewDialer 在 DialerProxy 为空时返回的就是普通 dialer，所以两种情况都对 ✓。
	outbound.dialer = dialer.NewDialer(outbound.DialOptions()...)
	log.Infoln("[EasyTier](%s) dialer-proxy=%q interface=%q", option.Name, option.DialerProxy, option.Interface)
	if option.DialerProxy != "" {
		// 替对端拨号走这个口（尊重 dialer-proxy）；没配时留 nil ⇒ 与未配置该选项时行为完全一致 ✓
		outbound.forwardDialer = option.NewDialer(outbound.DialOptions())
		log.Infoln("[EasyTier](%s) forwarded dials go through dialer-proxy %q", option.Name, option.DialerProxy)
	}
	outbound.unregister = dns.RegisterEasyTierDnsClient(option.Name, easyTierDNSTransport{easytier: outbound})
	if option.Prewarm {
		// FORK(easytier-prewarm): 只调一次；阻塞在这个 goroutine 里等就绪，失败/中断都由上游 loop() 处理
		go func() {
			if err := outbound.ensureStarted(context.Background()); err != nil {
				log.Warnln("[EasyTier](%s) prewarm: %v", option.Name, err)
			}
		}()
	}
	return outbound, nil
}

func (e *EasyTier) ensureStarted(ctx context.Context) error {
	e.loopOnce.Do(func() {
		go e.loop()
	})
	for {
		if err := e.ctx.Err(); err != nil {
			return errEasyTierClosed
		}
		e.startMu.Lock()
		closed := e.closed
		readyCh := e.readyCh
		e.startMu.Unlock()
		if closed {
			return errEasyTierClosed
		}
		e.mu.Lock()
		instance := e.instance
		e.mu.Unlock()
		if instance != nil && instance.State() == corehost.StateRunning {
			return nil
		}
		if readyCh == nil {
			e.startMu.Lock()
			if e.readyCh == nil {
				e.readyCh = make(chan struct{})
			}
			readyCh = e.readyCh
			e.startMu.Unlock()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-e.ctx.Done():
			return errEasyTierClosed
		case <-readyCh:
		}
	}
}

func (e *EasyTier) signalReady() {
	e.startMu.Lock()
	if e.readyCh != nil {
		close(e.readyCh)
		e.readyCh = nil
	}
	e.startMu.Unlock()
}

func (e *EasyTier) loop() {
	backoff := easyTierMinBackoff
	for {
		if e.ctx.Err() != nil {
			return
		}
		e.startMu.Lock()
		closed := e.closed
		e.startMu.Unlock()
		if closed {
			return
		}
		// FORK(easytier-resilience): 兜底——init 里任何 panic 都不能带走整个内核进程
		err := func() (err error) {
			defer func() {
				if r := recover(); r != nil {
					log.Errorln("[EasyTier](%s) init panicked: %v", e.Name(), r)
					err = fmt.Errorf("easytier: init panicked: %v", r)
				}
			}()
			return e.init()
		}()
		if err != nil {
			log.Warnln("[EasyTier](%s) start failed: %v; retry in %s", e.Name(), err, backoff)
			_ = e.shutdown()
			timer := time.NewTimer(backoff)
			select {
			case <-e.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if backoff < easyTierMaxBackoff {
				backoff *= 2
				if backoff > easyTierMaxBackoff {
					backoff = easyTierMaxBackoff
				}
			}
			continue
		}
		backoff = easyTierMinBackoff
		e.signalReady()
		reason := e.serve()
		_ = e.shutdown()
		if e.ctx.Err() != nil {
			return
		}
		e.startMu.Lock()
		closed = e.closed
		e.startMu.Unlock()
		if closed {
			return
		}
		if reason == "" {
			reason = "instance stopped"
		}
		log.Warnln("[EasyTier](%s) %s; restarting in %s", e.Name(), reason, backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-e.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if backoff < easyTierMaxBackoff {
			backoff *= 2
			if backoff > easyTierMaxBackoff {
				backoff = easyTierMaxBackoff
			}
		}
	}
}

func (e *EasyTier) init() error {
	if err := os.MkdirAll(e.stateDir, 0o755); err != nil {
		return fmt.Errorf("easytier: create state-dir: %w", err)
	}
	instanceID := loadInstanceID(e.stateDir)
	instanceName := e.option.InstanceName
	if instanceName == "" {
		instanceName = e.option.Name
	}
	// FORK(easytier-guestlog): hand the guest's stdout/stderr to mihomo's log. Without it the
	// WASI module's tracing output goes to io.Discard and an embedded instance is a black box.
	guestLog := easytier.NewGuestLogWriter(instanceName)
	host, err := corehost.New(e.ctx, corehost.Options{
		Platform:  easytier.ServicesWithForward(e.dialer, e.forwardDialer, easytier.HostEnvironmentSnapshot(e.option.Interface, e.option.Listeners)),
		LogWriter: guestLog,
	})
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.host = host
	e.guestLog = guestLog
	e.mu.Unlock()

	// FORK(easytier-guestlog): the guest owns a module-level logger that starts at
	// INFO; the node-level log-level has to be pushed through the existing ABI,
	// otherwise debug/trace配置对 guest 完全无效。Set it per host (rebuilt on retry).
	if err := host.SetLogLevel(e.ctx, e.logLevel); err != nil {
		return fmt.Errorf("easytier: set guest log level: %w", err)
	}
	instance, err := host.CreateInstanceTOML(e.ctx, instanceName, instanceID, e.configTOML)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.instance = instance
	e.instanceID = instance.ID()
	e.mu.Unlock()
	if err := writeInstanceID(e.stateDir, instance.ID()); err != nil {
		return err
	}
	if err := instance.Start(e.ctx); err != nil {
		return err
	}
	log.Infoln("[EasyTier](%s) instance %s running", e.Name(), instance.ID())
	// FORK(easytier-dynamic-env): push the current snapshot once and start the 30s watcher;
	// both share the instance lifetime and stop before the instance closes.
	initialEnvironment := easytier.HostEnvironmentSnapshot(e.option.Interface, e.option.Listeners)
	if err := instance.UpdateEnvironment(e.ctx, initialEnvironment); err != nil {
		log.Warnln("[EasyTier](%s) initial host environment push failed: %v", e.Name(), err)
	} else {
		log.Infoln("[EasyTier](%s) initial host environment pushed: interface_ipv4s=%v", e.Name(), initialEnvironment.InterfaceIPv4s)
	}
	envWatcher := easytier.StartHostEnvWatcher(e.ctx, e.Name(), e.option.Interface, e.option.Listeners, func(ctx context.Context, snapshot platform.EnvironmentSnapshot) error {
		return instance.UpdateEnvironment(ctx, snapshot)
	})
	e.mu.Lock()
	e.envWatcher = envWatcher
	e.mu.Unlock()
	log.Infoln("[EasyTier](%s) host environment watcher started", e.Name())
	// FORK(easytier-proxy-networks): proxy-networks 只写创建期 TOML 是不生效的 ——
	// guest 的 TOML 反序列化路径不调用 add_proxy_cidr，只有它的 CLI 与 config-patch RPC
	// 那条路才会，所以本节点公告不出去、对端学不到路由。实例起来后对账一次。
	// 失败如实返回：静默不公告正是这个字段以前的病。
	if err := easytier.ApplyProxyNetworks(e.ctx, instance, e.option.ProxyNetworks); err != nil {
		return err
	}
	if len(e.option.ProxyNetworks) > 0 {
		log.Infoln("[EasyTier](%s) proxy networks announced: %v", e.Name(), e.option.ProxyNetworks)
	}
	// FORK(easytier-lan-announce): 自动检测 LAN 并映射公告。首次检测同步做（失败只告警），
	// 之后按周期重试；真实前缀变化时 2s 去抖，再 Remove 旧 real + Add 新映射。
	if e.autoProxy.Enabled {
		announcer := easytier.NewLANAnnouncer(easytier.LANAnnounceOptions{
			Detector: &easytier.DefaultDetector{
				Interface:         e.autoProxy.Interface,
				FallbackInterface: e.option.Interface,
				MinPrefix:         e.autoProxy.MinPrefix,
				Base:              e.autoProxy.Mapped,
				Exclude:           e.autoProxy.Exclude,
			},
			Base:     e.autoProxy.Mapped,
			Interval: e.autoProxy.Interval,
			Apply: func(ctx context.Context, desired, managed []easytier.ProxyNetworkSpec) error {
				return easytier.ReconcileProxyNetworks(ctx, instance, desired, managed)
			},
			Infof: func(format string, args ...any) {
				log.Infoln("[EasyTier](%s) "+format, append([]any{e.Name()}, args...)...)
			},
			Warnf: func(format string, args ...any) {
				log.Warnln("[EasyTier](%s) "+format, append([]any{e.Name()}, args...)...)
			},
		})
		e.mu.Lock()
		e.lanAnnouncer = announcer
		e.mu.Unlock()
		announcer.Start(e.ctx)
		log.Infoln("[EasyTier](%s) auto LAN announce enabled (mapped base %s, interval %s, min-prefix %d)", e.Name(), e.autoProxy.Mapped, e.autoProxy.Interval, e.autoProxy.MinPrefix)
	}
	// FORK(easytier-tun-dhcp): DHCP 模式下地址在 Start 后才由 guest 分配（bootstrap
	// 实测 ~2-3s）；先等到它，后续 egress/TUN 全部用这个局部 prefix。静态 ipv4
	// 路径不会进入这里（不新增 RPC/等待，AC4）。
	tunPrefix := e.tunPrefix
	if e.tunPrefixDynamic {
		prefix, err := waitGuestTunPrefix(e.ctx, instance)
		if err != nil {
			return err
		}
		e.mu.Lock()
		e.tunPrefix = prefix
		e.mu.Unlock()
		tunPrefix = prefix
		log.Infoln("[EasyTier](%s) DHCP overlay address %s", e.Name(), prefix)
	}
	// FORK(easytier-tun): 登记"经 overlay 送出"的出口 —— 宿主 mihomo 的 TUN 栈给 overlay
	// 对端的回包必须交回 guest，写进 TUN 设备会被内核丢掉（Linux 判 martian 源 / macOS 需
	// net.inet.ip.forwarding）。有了它，借出口一侧才可能收到 SYN-ACK。
	if egress := easytier.NewPlaneEgress(e.ctx, instance, tunPrefix); egress != nil {
		easytier.PublishOverlayEgress(egress)
		e.mu.Lock()
		e.overlayEgress = egress
		e.mu.Unlock()
		log.Infoln("[EasyTier](%s) overlay egress ready on %s", e.Name(), tunPrefix)
	}
	// FORK(easytier-tun): 接上宿主 TUN 设备与实例包面（需要 root / CAP_NET_ADMIN）
	if e.option.Tun {
		tunMetric, err := easytier.ResolveTunRouteMetric(e.option.TunRouteMetric, tunPrefix)
		if err != nil {
			return err
		}
		bridge, err := easytier.StartTunBridge(e.ctx, easytier.TunDeviceOptions{
			Prefix:    tunPrefix,
			MTU:       e.option.MTU,
			Routes:    e.tunRoutes,
			Metric:    tunMetric,
			MetricSet: e.option.TunRouteMetric != 0,
		}, instance)
		if err != nil {
			return err
		}
		e.mu.Lock()
		e.tunBridge = bridge
		e.mu.Unlock()
		log.Infoln("[EasyTier](%s) tun mode enabled on %s", e.Name(), tunPrefix)
	}
	// FORK(easytier-tun): upstream drains otherwise-unused host packets (#3400).
	// With tun:true the fork's TUN bridge already consumes ReceivePacket (see
	// component/easytier/tun_bridge.go), so a second drainer would race it for the
	// same packets and starve the device; drain only when no bridge exists.
	if !e.option.Tun {
		go e.drainHostPackets(instance)
	}
	return nil
}

// The outbound uses the core's netstack, not a host TUN device. Drain unused
// raw IP packets so the bounded host packet queue cannot stall the data plane.
// ReceivePacket unblocks when the instance closes or the adapter is canceled.
func (e *EasyTier) drainHostPackets(instance *corehost.Instance) {
	for {
		if _, err := instance.ReceivePacket(e.ctx); err != nil {
			return
		}
	}
}

func (e *EasyTier) currentInstance() (*corehost.Instance, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.instance == nil {
		return nil, errors.New("easytier instance is not ready")
	}
	return e.instance, nil
}

func (e *EasyTier) serve() string {
	e.mu.Lock()
	instance := e.instance
	e.mu.Unlock()
	if instance == nil {
		return "instance is not ready"
	}
	// Manual connectors retry inside core (reconnect_interval, default 1s).
	// Events() is best-effort: a full host queue drops the event and does not
	// stall the guest. Drain it for logs; recreate only when the stream closes.
	events := instance.Events()
	if events == nil {
		if err := instance.Wait(e.ctx); err != nil && e.ctx.Err() == nil {
			return err.Error()
		}
		return "instance stopped"
	}
	// FORK(easytier-tun-dhcp): DHCP 地址可能在运行期迁移（bootstrap → peer 子网、
	// DHCP 冲突重分配）；在同一个 serve goroutine 里对账，替换失败返回原因，
	// 由既有 loop() 的 shutdown+backoff 自愈。
	var tunTick <-chan time.Time
	if e.tunPrefixDynamic {
		ticker := time.NewTicker(tunAddressReconcile)
		defer ticker.Stop()
		tunTick = ticker.C
	}
	for {
		select {
		case <-e.ctx.Done():
			return ""
		case <-tunTick:
			if err := e.reconcileGuestTunPrefix(instance); err != nil {
				return fmt.Sprintf("tun overlay address change: %v", err)
			}
		case event, ok := <-events:
			if !ok {
				return "instance stopped"
			}
			switch event.Kind {
			case "peer_added", "peer_removed":
				log.Infoln("[EasyTier](%s) %s: %s", e.Name(), event.Kind, event.Message)
			default:
				log.Debugln("[EasyTier](%s) %s: %s", e.Name(), event.Kind, event.Message)
			}
		}
	}
}

func (e *EasyTier) overlayNodes(ctx context.Context) ([]easytier.Node, error) {
	instance, err := e.currentInstance()
	if err != nil {
		return nil, err
	}
	var nodes []easytier.Node
	info, err := instance.ShowNodeInfo(ctx)
	if err == nil && info != nil {
		node := easytier.Node{Hostname: info.GetHostname()}
		if ip, parseErr := easytier.ParseNodeIPv4(info.GetIpv4Addr()); parseErr == nil {
			node.IPv4 = ip
		}
		if node.Hostname != "" || node.IPv4.IsValid() {
			nodes = append(nodes, node)
		}
	}
	routes, err := instance.ListRoute(ctx)
	if err != nil {
		if len(nodes) == 0 {
			return nil, err
		}
		return nodes, nil
	}
	for _, route := range routes {
		if route == nil {
			continue
		}
		inet := route.GetIpv4Addr()
		if inet == nil || inet.GetAddress() == nil {
			continue
		}
		nodes = append(nodes, easytier.Node{
			Hostname: route.GetHostname(),
			IPv4:     easytier.IPv4FromUint32(inet.GetAddress().GetAddr()),
		})
	}
	return nodes, nil
}

func (e *EasyTier) resolveIPv4(ctx context.Context, host string) (netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if !ip.Is4() {
			return netip.Addr{}, fmt.Errorf("easytier: overlay dial supports IPv4 only")
		}
		return ip, nil
	}
	nodes, err := e.overlayNodes(ctx)
	if err != nil {
		return netip.Addr{}, err
	}
	if ip, ok := easytier.LookupOverlayHost(host, e.zone, nodes); ok {
		return ip, nil
	}
	if easytier.IsMagicDNS(host, e.zone) {
		return netip.Addr{}, fmt.Errorf("easytier: overlay hostname %q was not found", host)
	}
	// FORK(easytier-dns): resolve the target with the kernel's DNS, not with the
	// proxy-server resolver. This host is a dial target, not a proxy server address, and
	// resolving it through ProxyServerHostResolver bypassed dns.nameserver-policy - so a
	// domain routed into the overlay could not be resolved by a nameserver reachable only
	// through that same overlay.
	hostResolver := resolver.DefaultResolver
	if hostResolver == nil {
		hostResolver = resolver.ProxyServerHostResolver
	}
	ips, err := resolver.LookupIPv4WithResolver(ctx, host, hostResolver)
	if err != nil {
		return netip.Addr{}, err
	}
	if len(ips) == 0 {
		return netip.Addr{}, fmt.Errorf("easytier: resolve %q: no IPv4 address", host)
	}
	return ips[0], nil
}

func (e *EasyTier) DialContext(ctx context.Context, metadata *C.Metadata) (_ C.Conn, err error) {
	if err = e.ensureStarted(ctx); err != nil {
		return nil, err
	}
	host := metadata.Host
	if host == "" && metadata.DstIP.IsValid() {
		host = metadata.DstIP.String()
	}
	ip, err := e.resolveIPv4(ctx, host)
	if err != nil {
		return nil, err
	}
	instance, err := e.currentInstance()
	if err != nil {
		return nil, err
	}
	address := net.JoinHostPort(ip.String(), fmt.Sprintf("%d", metadata.DstPort))
	conn, err := instance.Dial(ctx, "tcp4", address)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, errors.New("conn is nil")
	}
	return NewConn(conn, e), nil
}

func (e *EasyTier) ListenPacketContext(ctx context.Context, metadata *C.Metadata) (_ C.PacketConn, err error) {
	if err = e.ensureStarted(ctx); err != nil {
		return nil, err
	}
	if err = e.ResolveUDP(ctx, metadata); err != nil {
		return nil, err
	}
	instance, err := e.currentInstance()
	if err != nil {
		return nil, err
	}
	pc, err := instance.ListenPacket("udp4", ":0")
	if err != nil {
		return nil, err
	}
	if pc == nil {
		return nil, errors.New("packetConn is nil")
	}
	return NewPacketConn(pc, e), nil
}

func (e *EasyTier) ResolveUDP(ctx context.Context, metadata *C.Metadata) error {
	if metadata.Host != "" {
		ip, err := e.resolveIPv4(ctx, metadata.Host)
		if err != nil {
			return fmt.Errorf("can't resolve ip: %w", err)
		}
		metadata.DstIP = ip
		return nil
	}
	if metadata.DstIP.IsValid() && !metadata.DstIP.Is4() {
		return fmt.Errorf("easytier: overlay dial supports IPv4 only")
	}
	return nil
}

func (e *EasyTier) ProxyInfo() C.ProxyInfo {
	info := e.Base.ProxyInfo()
	info.DialerProxy = e.option.DialerProxy
	return info
}

func (e *EasyTier) IsL3Protocol(*C.Metadata) bool {
	return true
}

func (e *EasyTier) Close() error {
	e.cancel()
	if e.unregister != nil {
		e.unregister()
	}
	e.startMu.Lock()
	e.closed = true
	if e.readyCh != nil {
		close(e.readyCh)
		e.readyCh = nil
	}
	e.startMu.Unlock()
	return e.shutdown()
}

func (e *EasyTier) shutdown() error {
	ctx, cancel := context.WithTimeout(context.Background(), C.DefaultTCPTimeout)
	defer cancel()
	e.mu.Lock()
	instance := e.instance
	host := e.host
	guestLog := e.guestLog
	e.instance = nil
	e.host = nil
	e.guestLog = nil
	e.mu.Unlock()
	e.mu.Lock()
	tunBridge := e.tunBridge
	e.tunBridge = nil
	overlayEgress := e.overlayEgress
	e.overlayEgress = nil
	lanAnnouncer := e.lanAnnouncer
	e.lanAnnouncer = nil
	envWatcher := e.envWatcher
	e.envWatcher = nil
	e.mu.Unlock()
	// FORK(easytier-dynamic-env): 先停环境 watcher，再关实例；Stop 会等 goroutine 退出。
	if envWatcher != nil {
		envWatcher.Stop()
		log.Infoln("[EasyTier](%s) host environment watcher stopped", e.Name())
	}
	// FORK(easytier-lan-announce): 先停 ticker，再关实例；Stop 会等 goroutine 退出。
	if lanAnnouncer != nil {
		lanAnnouncer.Stop()
	}
	// FORK(easytier-tun): 先撤出向出口（否则宿主栈会往已停的实例里塞包），再停包面搬运并关设备
	easytier.ClearOverlayEgress(overlayEgress)
	if tunBridge != nil {
		_ = tunBridge.Close()
	}
	var err error
	if instance != nil {
		err = instance.Close(ctx)
	}
	if host != nil {
		if hostErr := host.Close(ctx); err == nil {
			err = hostErr
		}
	}
	if guestLog != nil {
		// FORK(easytier-guestlog): 冲刷最后一行（半行也要留证）
		_ = guestLog.Close()
	}
	return err
}

func loadInstanceID(stateDir string) string {
	contents, err := os.ReadFile(filepath.Join(stateDir, easyTierInstanceIDFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(contents))
}

func writeInstanceID(stateDir, id string) error {
	if id == "" {
		return nil
	}
	path := filepath.Join(stateDir, easyTierInstanceIDFile)
	return os.WriteFile(path, []byte(id+"\n"), 0o600)
}
