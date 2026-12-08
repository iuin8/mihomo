package executor

import (
	"testing"

	"github.com/metacubex/mihomo/adapter/outboundgroup"
	"github.com/metacubex/mihomo/config"
	"github.com/metacubex/mihomo/tunnel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const reuseBaseConfig = `
proxies:
- name: stable
  type: direct
- name: changing
  type: direct
proxy-groups:
- name: pick
  type: select
  proxies: [stable, changing]
`

func parseWithPrevious(t *testing.T, text string, previous *config.Config) *config.Config {
	t.Helper()
	cfg, err := config.ParseWithPrevious([]byte(text), previous)
	require.NoError(t, err)
	return cfg
}

func TestParseWithPreviousReusesUnchangedProxies(t *testing.T) {
	previous := parseWithPrevious(t, reuseBaseConfig, nil)
	stableBefore := previous.Proxies["stable"]
	changingBefore := previous.Proxies["changing"]
	require.NotNil(t, stableBefore)
	require.NotNil(t, changingBefore)

	next := parseWithPrevious(t, `
proxies:
- name: stable
  type: direct
- name: changing
  type: reject
proxy-groups:
- name: pick
  type: select
  proxies: [stable, changing]
`, previous)

	assert.Equal(t, stableBefore, next.Proxies["stable"], "an unchanged outbound must keep its object")
	assert.NotEqual(t, changingBefore, next.Proxies["changing"], "a changed outbound must be rebuilt")
}

func TestParseWithPreviousBindsGroupsToReusedProxies(t *testing.T) {
	previous := parseWithPrevious(t, reuseBaseConfig, nil)
	stableBefore := previous.Proxies["stable"]

	next := parseWithPrevious(t, reuseBaseConfig, previous)

	group, ok := next.Proxies["pick"].Adapter().(*outboundgroup.Selector)
	require.True(t, ok, "pick must still be a selector")
	members := group.Proxies()
	require.Len(t, members, 2)
	assert.Equal(t, stableBefore, members[0], "the group must reference the reused object, not a fresh one")
}

func TestParseWithPreviousWithoutPreviousBuildsFreshProxies(t *testing.T) {
	first := parseWithPrevious(t, reuseBaseConfig, nil)
	second := parseWithPrevious(t, reuseBaseConfig, nil)

	assert.NotEqual(t, first.Proxies["stable"], second.Proxies["stable"])
}

func TestParseWithPreviousRebuildsOnAnyRawDifference(t *testing.T) {
	previous := parseWithPrevious(t, reuseBaseConfig, nil)
	stableBefore := previous.Proxies["stable"]

	next := parseWithPrevious(t, `
proxies:
- name: stable
  type: direct
  udp: true
- name: changing
  type: direct
proxy-groups:
- name: pick
  type: select
  proxies: [stable, changing]
`, previous)

	assert.NotEqual(t, stableBefore, next.Proxies["stable"], "any raw proxy change must rebuild the outbound")
}

func TestParseWithBytesDoesNotReuse(t *testing.T) {
	require.NoError(t, ReplaceConfigFromBytes([]byte(reuseBaseConfig), true))
	applied := tunnel.Proxies()["stable"]
	require.NotNil(t, applied)

	parsed, err := ParseWithBytes([]byte(reuseBaseConfig))
	require.NoError(t, err)

	assert.NotEqual(t, applied, parsed.Proxies["stable"], "validation parses (-t) must not reuse the running config")
}

func TestReplaceConfigRejectsInvalidConfigWithoutApplying(t *testing.T) {
	require.NoError(t, ReplaceConfigFromBytes([]byte(reuseBaseConfig), true))
	stableBefore := tunnel.Proxies()["stable"]
	require.NotNil(t, stableBefore)

	err := ReplaceConfigFromBytes([]byte("proxies: [not-a-proxy]"), true)
	require.Error(t, err)
	assert.Equal(t, stableBefore, tunnel.Proxies()["stable"], "a rejected configuration must leave the running config untouched")
}

func TestReplaceConfigReusesUnchangedOutbounds(t *testing.T) {
	require.NoError(t, ReplaceConfigFromBytes([]byte(reuseBaseConfig), true))
	stableBefore := tunnel.Proxies()["stable"]
	require.NotNil(t, stableBefore)

	require.NoError(t, ReplaceConfigFromBytes([]byte(`
proxies:
- name: stable
  type: direct
- name: changing
  type: reject
- name: added
  type: direct
proxy-groups:
- name: pick
  type: select
  proxies: [stable, changing, added]
`), true))

	assert.Equal(t, stableBefore, tunnel.Proxies()["stable"], "a reload must keep an unchanged outbound alive")
	assert.Contains(t, tunnel.Proxies(), "added")
}
