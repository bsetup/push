package transport

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// proxied собирает запрос с заданным адресом пира и заголовками цепочки прокси.
func proxied(t *testing.T, remote string, headers map[string]string) *http.Request {
	t.Helper()
	r, err := http.NewRequest(http.MethodGet, "/bitrix/sub/", nil)
	require.NoErrorf(t, err, "тестовый запрос обязан собираться")
	r.RemoteAddr = remote
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

func networks(t *testing.T, cidrs ...string) Allowlist {
	t.Helper()
	nets, err := NewAllowlist(cidrs)
	require.NoErrorf(t, err, "сети %v обязаны разбираться: конфиг их уже провалидировал", cidrs)
	return nets
}

// Адрес источника определяется по trusted_proxies (NFR-20, ADR-0015): заголовкам
// цепочки верим только от прокси из доверенной сети.
func TestClientAddr(t *testing.T) {
	tests := []struct {
		name    string
		trusted []string
		remote  string
		headers map[string]string
		want    string
	}{
		{
			name:    "без доверенных сетей адрес всегда пиров",
			trusted: nil,
			remote:  "203.0.113.7:5555",
			headers: map[string]string{"X-Forwarded-For": "198.51.100.1"},
			want:    "203.0.113.7",
		},
		{
			name:    "недоверенный пир: заголовку цепочки не верим",
			trusted: []string{"10.0.0.0/8"},
			remote:  "203.0.113.7:5555",
			headers: map[string]string{"X-Forwarded-For": "198.51.100.1"},
			want:    "203.0.113.7",
		},
		{
			name:    "доверенный пир: берём крайний правый недоверенный из цепочки",
			trusted: []string{"10.0.0.0/8"},
			remote:  "10.1.2.3:5555",
			headers: map[string]string{"X-Forwarded-For": "198.51.100.1, 203.0.113.9, 10.0.0.5"},
			want:    "203.0.113.9",
		},
		{
			name:    "доверенный пир и целиком доверенная цепочка: берём крайний левый",
			trusted: []string{"10.0.0.0/8"},
			remote:  "10.1.2.3:5555",
			headers: map[string]string{"X-Forwarded-For": "10.9.9.9, 10.0.0.5"},
			want:    "10.9.9.9",
		},
		{
			name:    "доверенный пир без X-Forwarded-For: читаем X-Real-IP",
			trusted: []string{"10.0.0.0/8"},
			remote:  "10.1.2.3:5555",
			headers: map[string]string{"X-Real-IP": "198.51.100.1"},
			want:    "198.51.100.1",
		},
		{
			name:    "доверенный пир без заголовков цепочки: адрес пиров",
			trusted: []string{"10.0.0.0/8"},
			remote:  "10.1.2.3:5555",
			want:    "10.1.2.3",
		},
		{
			name:    "мусор в цепочке пропускается",
			trusted: []string{"10.0.0.0/8"},
			remote:  "10.1.2.3:5555",
			headers: map[string]string{"X-Forwarded-For": "198.51.100.1, не-адрес"},
			want:    "198.51.100.1",
		},
		{
			name:    "адрес с портом в цепочке разбирается",
			trusted: []string{"10.0.0.0/8"},
			remote:  "10.1.2.3:5555",
			headers: map[string]string{"X-Forwarded-For": "198.51.100.1:4242"},
			want:    "198.51.100.1",
		},
		{
			name:    "IPv6-пир в доверенной сети",
			trusted: []string{"::1/128"},
			remote:  "[::1]:5555",
			headers: map[string]string{"X-Forwarded-For": "2001:db8::1"},
			want:    "2001:db8::1",
		},
		{
			// Пир, пришедший как IPv4-in-IPv6, обязан попасть в свою же сеть
			// IPv4: без снятия обёртки доверенный прокси выглядел бы чужим и
			// цепочку от него отбросили бы.
			name:    "IPv4-in-IPv6 сопоставляется с сетью IPv4",
			trusted: []string{"10.0.0.0/8"},
			remote:  "[::ffff:10.1.2.3]:5555",
			headers: map[string]string{"X-Forwarded-For": "198.51.100.1"},
			want:    "198.51.100.1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := clientAddr(proxied(t, tt.remote, tt.headers), networks(t, tt.trusted...))
			assert.Equalf(t, tt.want, got.String(),
				"адрес источника для пира %s и заголовков %v при доверенных сетях %v", tt.remote, tt.headers, tt.trusted)
		})
	}
}

// Сопоставление идёт сетями, а не подстрокой (NFR-20, ADR-0015): запись
// 192.168.1.1/32 у оригинала совпала бы с 192.168.1.100 по случайному совпадению
// начала строки, и заголовку недоверенного клиента поверили бы.
func TestClientAddrMatchesNetworksNotStringPrefixes(t *testing.T) {
	trusted := networks(t, "192.168.1.1/32")

	got := clientAddr(proxied(t, "192.168.1.100:5555", map[string]string{"X-Forwarded-For": "198.51.100.1"}), trusted)

	assert.Equalf(t, "192.168.1.100", got.String(),
		"192.168.1.100 не входит в сеть 192.168.1.1/32 — заголовку цепочки от него верить нельзя")
}

// Неразбираемый адрес пира не должен ни паниковать, ни выдавать чужой адрес:
// ключ ограничителя частоты просто остаётся пустым.
func TestClientAddrToleratesUnparsablePeer(t *testing.T) {
	got := clientAddr(proxied(t, "не-адрес", nil), networks(t, "10.0.0.0/8"))

	assert.Falsef(t, got.IsValid(), "неразбираемый адрес пира обязан давать невалидный netip.Addr, получено %q", got)
}

// Список сетей разбирается один раз при сборке транспорта; неразбираемая запись —
// отказ, а не молчаливое «сеть не совпала ни с чем».
func TestParseNetworksRejectsNonCIDR(t *testing.T) {
	_, err := NewAllowlist([]string{"10.0.0.0/8", "192.168.1.1"})

	require.Errorf(t, err, "запись без длины префикса не является CIDR и обязана быть отвергнута")
	assert.Containsf(t, err.Error(), "192.168.1.1", "ошибка обязана называть непринятую запись: %v", err)
}

// Цепочка X-Forwarded-For читается по всем строкам заголовка, а не по первой
// (П3-03): клиент вправе прислать свою строку, и прокси, дописывающий адрес
// отдельной строкой, оказывается во второй. По первой строке клиент назначал
// бы себе адрес сам — и обходил бы ограничитель частоты по источнику.
func TestClientAddrReadsEveryForwardedForLine(t *testing.T) {
	r := proxied(t, "10.0.0.1:443", nil)
	r.Header.Add(headerForwardedFor, "198.51.100.7")
	r.Header.Add(headerForwardedFor, "203.0.113.9")

	got := clientAddr(r, networks(t, "10.0.0.0/8"))

	assert.Equalf(t, "203.0.113.9", got.String(),
		"источник — правый недоверенный адрес всей цепочки, а не первая строка, которую прислал клиент")
}
