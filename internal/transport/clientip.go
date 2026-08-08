package transport

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// Заголовки цепочки обратных прокси. Читаются только у запроса, пришедшего из
// сети security.trusted_proxies: иначе любой клиент назначал бы себе адрес сам.
const (
	headerForwardedFor = "X-Forwarded-For"
	headerRealIP       = "X-Real-IP"
)

// parseNetworks переводит записи конфигурации в сети. Валидатор конфига уже
// проверил нотацию (NFR-20), но собирать транспорт на молча выброшенной записи
// нельзя: неразбираемая сеть означала бы, что доверия нет там, где эксплуатант
// его задал.
func parseNetworks(cidrs []string) ([]netip.Prefix, error) {
	nets := make([]netip.Prefix, 0, len(cidrs))
	for _, s := range cidrs {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("сеть %q не разбирается как CIDR: %w", s, err)
		}
		nets = append(nets, p.Masked())
	}
	return nets, nil
}

// clientAddr — адрес источника запроса для логов, метрик и ограничителя частоты.
//
// Сопоставление идёт сетями через netip.Prefix.Contains, а не подстрокой, как у
// оригинала: запись 192.168.1.1 совпала бы у него и с 192.168.1.100 по
// случайному совпадению начала строки (ADR-0015, NFR-20).
//
// Цепочка читается справа налево: слева её дописывает кто угодно, а справа —
// только собственные прокси, поэтому первый недоверенный справа и есть первый
// адрес, за который никто из доверенных не ручается. Целиком доверенная цепочка
// означает, что клиент сам сидит в доверенной сети, — тогда берётся её начало.
func clientAddr(r *http.Request, trusted []netip.Prefix) netip.Addr {
	peer, ok := parseAddr(r.RemoteAddr)
	if !ok || !contains(trusted, peer) {
		return peer
	}

	if chain := forwardedChain(r.Header.Get(headerForwardedFor)); len(chain) > 0 {
		for i := len(chain) - 1; i >= 0; i-- {
			if !contains(trusted, chain[i]) {
				return chain[i]
			}
		}
		return chain[0]
	}

	if forwarded, ok := parseAddr(r.Header.Get(headerRealIP)); ok {
		return forwarded
	}
	return peer
}

// forwardedChain разбирает X-Forwarded-For. Неразбираемые записи пропускаются:
// цепочку дописывает не только наш прокси, и мусор в её начале не повод терять
// адреса, которые разобрались.
func forwardedChain(value string) []netip.Addr {
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	chain := make([]netip.Addr, 0, len(parts))
	for _, part := range parts {
		if addr, ok := parseAddr(strings.TrimSpace(part)); ok {
			chain = append(chain, addr)
		}
	}
	return chain
}

// parseAddr принимает и голый адрес, и запись host:port: RemoteAddr всегда несёт
// порт, а прокси в цепочку его иногда дописывают, иногда нет.
func parseAddr(s string) (netip.Addr, bool) {
	if s == "" {
		return netip.Addr{}, false
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		return normalize(addr), true
	}
	host, _, err := net.SplitHostPort(s)
	if err != nil {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return normalize(addr), true
}

// normalize снимает две формы записи, при которых Contains не сработал бы:
// IPv4-in-IPv6 (::ffff:10.0.0.1 против сети 10.0.0.0/8) и зону интерфейса.
func normalize(addr netip.Addr) netip.Addr { return addr.Unmap().WithZone("") }

func contains(nets []netip.Prefix, addr netip.Addr) bool {
	for _, n := range nets {
		if n.Contains(addr) {
			return true
		}
	}
	return false
}
