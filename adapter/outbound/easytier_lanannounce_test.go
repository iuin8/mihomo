//go:build !no_easytier

package outbound

import (
	"net/netip"
	"testing"
	"time"
)

func TestAutoProxyNetworkSettings(t *testing.T) {
	// 关闭：返回默认值且 Enabled=false。
	settings, err := (EasyTierOption{}).autoProxyNetworkSettings()
	if err != nil {
		t.Fatalf("disabled: %v", err)
	}
	if settings.Enabled {
		t.Fatal("disabled settings must have Enabled=false")
	}

	// 开启 + 全部默认值。
	settings, err = (EasyTierOption{ProxyNetworksAuto: true}).autoProxyNetworkSettings()
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if !settings.Enabled || settings.Mapped.String() != "10.146.0.0/16" || settings.Interval != 30*time.Second || settings.MinPrefix != 16 {
		t.Fatalf("defaults = %+v", settings)
	}

	// 自定义各项。
	settings, err = (EasyTierOption{
		ProxyNetworksAuto:          true,
		ProxyNetworksAutoMapped:    "10.150.0.0/16",
		ProxyNetworksAutoInterface: " en1 ",
		ProxyNetworksAutoInterval:  "45s",
		ProxyNetworksAutoMinPrefix: 20,
		ProxyNetworksAutoExclude:   []string{"10.8.0.0/16"},
	}).autoProxyNetworkSettings()
	if err != nil {
		t.Fatalf("custom: %v", err)
	}
	if settings.Mapped.String() != "10.150.0.0/16" || settings.Interface != "en1" || settings.Interval != 45*time.Second || settings.MinPrefix != 20 {
		t.Fatalf("custom = %+v", settings)
	}
	if len(settings.Exclude) != 1 || settings.Exclude[0] != netip.MustParsePrefix("10.8.0.0/16") {
		t.Fatalf("exclude = %v", settings.Exclude)
	}

	// 互斥：auto 与手动 proxy-networks 不能同时开。
	if _, err := (EasyTierOption{ProxyNetworksAuto: true, ProxyNetworks: []string{"192.168.4.0/22"}}).autoProxyNetworkSettings(); err == nil {
		t.Fatal("auto + manual proxy-networks must fail")
	}

	// 非法输入。
	bad := []EasyTierOption{
		{ProxyNetworksAuto: true, ProxyNetworksAutoMapped: "10.146.0.0/24"},
		{ProxyNetworksAuto: true, ProxyNetworksAutoInterval: "nope"},
		{ProxyNetworksAuto: true, ProxyNetworksAutoMinPrefix: 8},
		{ProxyNetworksAuto: true, ProxyNetworksAutoExclude: []string{"bad"}},
	}
	for i, option := range bad {
		if _, err := option.autoProxyNetworkSettings(); err == nil {
			t.Fatalf("bad option %d must fail: %+v", i, option)
		}
	}
}
