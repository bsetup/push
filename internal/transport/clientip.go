package transport

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

const (
	headerForwardedFor = "X-Forwarded-For"
	headerRealIP       = "X-Real-IP"
)

type Allowlist struct {
	nets []netip.Prefix
}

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

// AllowsPeer проверяет RemoteAddr: заголовок клиент может подделать.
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

// clientAddr идёт справа налево: первому недоверенному адресу дальше доверять нельзя (ADR-0015).
func clientAddr(r *http.Request, trusted Allowlist) netip.Addr {
	peer, ok := parseAddr(r.RemoteAddr)
	if !ok || !trusted.contains(peer) {
		return peer
	}

	// Все строки X-Forwarded-For нужны: прокси может добавить отдельную строку (ADR-0045).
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

// normalize убирает IPv4-in-IPv6 и зону, мешающие совпадению с CIDR.
func normalize(addr netip.Addr) netip.Addr { return addr.Unmap().WithZone("") }

const clientPrefixIPv6 = 64

// clientKey нормализует IPv4-in-IPv6 независимо от источника адреса (ADR-0058).
func clientKey(addr netip.Addr) string {
	addr = addr.Unmap()
	if !addr.Is6() {
		return clientText(addr)
	}
	// Ошибка у Prefix — только у длины вне 0…128.
	p, _ := addr.Prefix(clientPrefixIPv6)
	return p.String()
}

func clientText(addr netip.Addr) string {
	if !addr.IsValid() {
		return ""
	}
	return addr.String()
}
