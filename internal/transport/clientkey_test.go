package transport

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRateLimitKeysIPv6ByPrefix64(t *testing.T) {
	for _, tt := range []struct {
		name, first, second string
		shared              bool
	}{
		{"IPv6 одной /64", "2001:db8:1:2::1", "2001:db8:1:2:ffff:ffff:ffff:ffff", true},
		{"IPv6 соседних /64", "2001:db8:1:2::1", "2001:db8:1:3::1", false},
		{"IPv4 — адрес целиком", "203.0.113.7", "203.0.113.8", false},
		{"IPv4 и он же в IPv6", "::ffff:203.0.113.7", "203.0.113.7", true},
		{"IPv4 в IPv6 — не общая сеть ::ffff:0:0/64", "::ffff:203.0.113.7", "::ffff:203.0.113.8", false},
		{"неразобранный адрес — общий пустой ключ", "unknown", "garbage", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newFullHarness(t, frozenRateLimit(1))

			require.Truef(t, admitted(t, h, tt.first), "первый запрос %s укладывается в корзину", tt.first)
			assert.Equalf(t, !tt.shared, admitted(t, h, tt.second),
				"корзина %s после запроса %s: общая — %v", tt.second, tt.first, tt.shared)
		})
	}
}

func TestAddrLimitKeysIPv6ByPrefix64(t *testing.T) {
	h := newFullHarness(t, withSlots(0, 1), longPoll)
	park(t, h, chanPrivate, "2001:db8:1:2::1")

	assert.Falsef(t, admitted(t, h, "2001:db8:1:2::2"), "адрес той же /64 делит место с припаркованным опросом")
	rec, ok := h.logs.find(slotRefusedMsg)
	require.Truef(t, ok, "отказ в месте обязан оставить запись, лог: %v", h.logs.all())
	assert.Equalf(t, "2001:db8:1:2::2", rec["client"], "запись называет адрес клиента, а не ключ его сети")
	assert.Truef(t, admitted(t, h, "2001:db8:1:3::1"), "адрес соседней /64 получает своё место")

	park(t, h, chanOther, "203.0.113.7")
	assert.Truef(t, admitted(t, h, "203.0.113.8"), "у IPv4 место — на адрес целиком, как прежде")
	assert.Falsef(t, admitted(t, h, "203.0.113.7"), "занятый IPv4-адрес места не получает")
}

func TestClientKeyOfRawAddress(t *testing.T) {
	for _, tt := range []struct {
		addr netip.Addr
		want string
	}{
		{netip.MustParseAddr("203.0.113.7"), "203.0.113.7"},
		{netip.MustParseAddr("::ffff:203.0.113.7"), "203.0.113.7"},
		{netip.MustParseAddr("2001:db8:1:2:ffff::9"), "2001:db8:1:2::/64"},
		{netip.MustParseAddr("fe80::1%eth0"), "fe80::/64"},
		{netip.Addr{}, ""},
	} {
		assert.Equalf(t, tt.want, clientKey(tt.addr), "ключ адреса %s", tt.addr)
	}
}
