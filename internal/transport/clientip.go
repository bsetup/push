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

// Allowlist — список доверенных сетей и решение «доверенный ли это адрес».
// Один примитив на все такие списки, как требует ADR-0015: доверенные прокси
// здесь же, в транспорте, а список доступа к pprof — в служебном слушателе
// (internal/app). Экспортирован ради второго: заводить два независимых
// сопоставления для одного и того же вопроса значило бы чинить ошибку дважды.
type Allowlist struct {
	nets []netip.Prefix
}

// NewAllowlist переводит записи конфигурации в сети. Валидатор конфига уже
// проверил нотацию (NFR-20), но собирать поверхность на молча выброшенной
// записи нельзя: неразбираемая сеть означала бы, что доверия нет там, где
// эксплуатант его задал, — или, у pprof, что ограничения нет вовсе.
func NewAllowlist(cidrs []string) (Allowlist, error) {
	nets := make([]netip.Prefix, 0, len(cidrs))
	for _, s := range cidrs {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return Allowlist{}, fmt.Errorf("сеть %q не разбирается как CIDR: %w", s, err)
		}
		nets = append(nets, p.Masked())
	}
	return Allowlist{nets: nets}, nil
}

// AllowsPeer отвечает, принадлежит ли списку фактический пир соединения.
// Заголовки цепочки прокси здесь не читаются намеренно: их проставляет тот, кто
// уже дозвонился, и доверять им в защитном списке означало бы отдавать доступ
// по значению, которое клиент назначает себе сам.
func (a Allowlist) AllowsPeer(r *http.Request) bool {
	addr, ok := parseAddr(r.RemoteAddr)
	return ok && a.contains(addr)
}

func (a Allowlist) contains(addr netip.Addr) bool {
	for _, n := range a.nets {
		if n.Contains(addr) {
			return true
		}
	}
	return false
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
func clientAddr(r *http.Request, trusted Allowlist) netip.Addr {
	peer, ok := parseAddr(r.RemoteAddr)
	if !ok || !trusted.contains(peer) {
		return peer
	}

	// Строк заголовка бывает несколько — клиент вправе прислать свою, а прокси
	// дописать адрес отдельной строкой, — и цепочка — все они по порядку:
	// по одной первой строке клиент назначал бы себе адрес сам (П3-03).
	if chain := forwardedChain(strings.Join(r.Header.Values(headerForwardedFor), ",")); len(chain) > 0 {
		for i := len(chain) - 1; i >= 0; i-- {
			if !trusted.contains(chain[i]) {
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

// clientPrefixIPv6 — длина префикса, которым IPv6-клиент входит в ключ
// источника: /64 — наименьшая сеть, которую провайдер выдаёт абоненту.
const clientPrefixIPv6 = 64

// clientKey — источник запроса ключом ограничителя частоты и предела
// соединений адреса (ADR-0058, «Ключ клиента»; ADR-0056). IPv4 — адрес
// целиком; IPv6 — его сеть /64: адресов в ней 2^64, и клиент, перебирающий
// их, иначе получал бы свою корзину и свои места на каждый (СК-28).
// ::ffff:203.0.113.7 — это IPv4-клиент двухстекового сокета, и ключ у него
// тот же, что у 203.0.113.7, а не ::/64 — одна корзина на весь IPv4.
// clientAddr отдаёт адрес уже без этой формы (normalize), но ключ не
// полагается на то, откуда пришёл адрес. Неразобранный адрес даёт пустой
// ключ: одна общая корзина честнее, чем строка «invalid IP», притворяющаяся
// адресом.
func clientKey(addr netip.Addr) string {
	addr = addr.Unmap()
	if !addr.Is6() {
		return clientText(addr)
	}
	// Ошибка у Prefix — только у длины вне 0…128.
	p, _ := addr.Prefix(clientPrefixIPv6)
	return p.String()
}

// clientText — адрес источника для журнала: целиком, и у IPv6 тоже — запись
// называет клиента, а не его корзину. Неразобранный адрес — пустая строка.
func clientText(addr netip.Addr) string {
	if !addr.IsValid() {
		return ""
	}
	return addr.String()
}
