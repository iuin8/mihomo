package easytier

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	apiconfig "github.com/easytier/easytier/easytier-go/proto/api/config"
)

// 契约：`proxy-networks` 必须**真的**下发到运行中的实例。只写创建期 TOML 是不够的
// （guest 的反序列化路径不调用 add_proxy_cidr），所以这里钉住两件事：
// 空配置不产生任何 RPC；配了就必须调用 PatchConfig，且解析拒绝非法输入。
func TestApplyProxyNetworks(t *testing.T) {
	ctx := context.Background()

	// 记录是否被调用，以及被调用了几次。
	var calls int
	var lastPatch *apiconfig.InstanceConfigPatch

	// 空列表 ⇒ 不调 RPC（行为与没有这个功能时完全一致）。
	if err := ApplyProxyNetworks(ctx, recorder{&calls, &lastPatch}, nil); err != nil {
		t.Fatalf("empty list must be a no-op, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("empty list must not call the guest, got %d calls", calls)
	}

	// 非法 CIDR ⇒ 报错，且不调 RPC。
	if err := ApplyProxyNetworks(ctx, recorder{&calls, &lastPatch}, []string{"not-a-cidr"}); err == nil {
		t.Fatal("invalid cidr must be reported")
	}
	if calls != 0 {
		t.Fatalf("invalid cidr must not reach the guest, got %d calls", calls)
	}

	// 合法输入 ⇒ 调一次，且带上正确的 cidr 与 ADD 动作。
	if err := ApplyProxyNetworks(ctx, recorder{&calls, &lastPatch}, []string{"0.0.0.0/0", "192.168.0.0/24"}); err != nil {
		t.Fatalf("valid list must be applied, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("valid list must call the guest exactly once, got %d", calls)
	}
	patches := lastPatch.GetProxyNetworks()
	if len(patches) != 2 {
		t.Fatalf("want 2 proxy network patches, got %d", len(patches))
	}
	if got := patches[0].GetCidr(); got.GetNetworkLength() != 0 || got.GetAddress().GetAddr() != 0 {
		t.Fatalf("0.0.0.0/0 encoded wrong: %+v", got)
	}
	// 192.168.0.0/24 ⇒ 0xC0A80000
	if got := patches[1].GetCidr(); got.GetNetworkLength() != 24 || got.GetAddress().GetAddr() != 0xC0A80000 {
		t.Fatalf("192.168.0.0/24 encoded wrong: len=%d addr=%#x", got.GetNetworkLength(), got.GetAddress().GetAddr())
	}
	for _, patch := range patches {
		if patch.GetAction() != apiconfig.ConfigPatchAction_ADD {
			t.Fatalf("want ADD action, got %v", patch.GetAction())
		}
	}
}

type recorder struct {
	calls *int
	last  **apiconfig.InstanceConfigPatch
}

func (r recorder) PatchConfig(_ context.Context, patch *apiconfig.InstanceConfigPatch) error {
	*r.calls++
	*r.last = patch
	return nil
}

func TestParseProxyNetworkSpecs(t *testing.T) {
	specs, err := ParseProxyNetworkSpecs([]string{"192.168.4.0/22", "192.168.31.0/24->10.146.0.0/24"})
	if err != nil {
		t.Fatalf("ParseProxyNetworkSpecs: %v", err)
	}
	if len(specs) != 2 {
		t.Fatalf("want 2 specs, got %d", len(specs))
	}
	if specs[0].Mapped.IsValid() {
		t.Fatalf("plain spec must not have mapped: %+v", specs[0])
	}
	if specs[1].Real.String() != "192.168.31.0/24" || specs[1].Mapped.String() != "10.146.0.0/24" {
		t.Fatalf("mapped spec = %+v", specs[1])
	}
	if _, err := ParseProxyNetworkSpecs([]string{"192.168.4.0/22->10.146.0.0/24"}); err == nil {
		t.Fatal("mismatched mapped length must fail")
	}
	if _, err := ParseProxyNetworkSpecs([]string{"192.168.4.0/22->bad"}); err == nil {
		t.Fatal("invalid mapped cidr must fail")
	}
}

func TestApplyProxyNetworksMappedEncoding(t *testing.T) {
	var calls int
	var lastPatch *apiconfig.InstanceConfigPatch
	if err := ApplyProxyNetworks(context.Background(), recorder{&calls, &lastPatch}, []string{"192.168.4.0/22->10.146.0.0/22"}); err != nil {
		t.Fatalf("ApplyProxyNetworks mapped: %v", err)
	}
	patches := lastPatch.GetProxyNetworks()
	if len(patches) != 1 {
		t.Fatalf("want 1 patch, got %d", len(patches))
	}
	if got := patches[0].GetMappedCidr(); got.GetNetworkLength() != 22 || got.GetAddress().GetAddr() != 0x0a920000 {
		t.Fatalf("mapped cidr encoded wrong: %+v", got)
	}
	if got := patches[0].GetCidr(); got.GetAddress().GetAddr() != 0xc0a80400 {
		t.Fatalf("real cidr encoded wrong: %+v", got)
	}
}

func TestReconcileProxyNetworks(t *testing.T) {
	var calls int
	var lastPatch *apiconfig.InstanceConfigPatch
	old := ProxyNetworkSpec{Real: netip.MustParsePrefix("192.168.4.0/22"), Mapped: netip.MustParsePrefix("10.146.0.0/22")}
	next := ProxyNetworkSpec{Real: netip.MustParsePrefix("10.0.7.0/24"), Mapped: netip.MustParsePrefix("10.146.0.0/24")}
	if err := ReconcileProxyNetworks(context.Background(), recorder{&calls, &lastPatch}, []ProxyNetworkSpec{next}, []ProxyNetworkSpec{old}); err != nil {
		t.Fatalf("ReconcileProxyNetworks: %v", err)
	}
	patches := lastPatch.GetProxyNetworks()
	if len(patches) != 2 {
		t.Fatalf("want REMOVE+ADD, got %d patches", len(patches))
	}
	if patches[0].GetAction() != apiconfig.ConfigPatchAction_REMOVE || patches[0].GetCidr().GetAddress().GetAddr() != 0xc0a80400 {
		t.Fatalf("remove patch = %+v", patches[0])
	}
	if patches[1].GetAction() != apiconfig.ConfigPatchAction_ADD || patches[1].GetMappedCidr().GetNetworkLength() != 24 {
		t.Fatalf("add patch = %+v", patches[1])
	}

	// 同一个 real 仍在 desired 里 ⇒ 不 Remove；空 desired+空 managed ⇒ 不调 RPC。
	calls = 0
	if err := ReconcileProxyNetworks(context.Background(), recorder{&calls, &lastPatch}, []ProxyNetworkSpec{old}, []ProxyNetworkSpec{old}); err != nil {
		t.Fatalf("ReconcileProxyNetworks unchanged: %v", err)
	}
	if calls != 1 {
		t.Fatalf("unchanged real should still ADD (guest dedups), calls=%d", calls)
	}
	calls = 0
	if err := ReconcileProxyNetworks(context.Background(), recorder{&calls, &lastPatch}, nil, nil); err != nil {
		t.Fatalf("ReconcileProxyNetworks empty: %v", err)
	}
	if calls != 0 {
		t.Fatalf("empty reconcile must not call the guest, calls=%d", calls)
	}
}

func TestRenderTOMLMappedProxyNetwork(t *testing.T) {
	rendered, err := Config{
		NetworkName:   "n",
		Peers:         []string{"tcp://127.0.0.1:11010"},
		ProxyNetworks: []string{"192.168.4.0/22->10.146.0.0/22"},
	}.RenderTOML()
	if err != nil {
		t.Fatalf("RenderTOML: %v", err)
	}
	for _, want := range []string{"cidr = \"192.168.4.0/22\"", "mapped_cidr = \"10.146.0.0/22\""} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered TOML missing %q:\n%s", want, rendered)
		}
	}
}
