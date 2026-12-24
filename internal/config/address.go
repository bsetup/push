package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

type endpoint struct {
	// Пустой hosts означает wildcard.
	hosts    []string
	wildcard bool
	port     uint16
}

var loopbackHosts = []string{"127.0.0.1", "::1"}

func parseEndpoint(address string) (endpoint, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return endpoint{}, fmt.Errorf("адрес не разбирается как host:port: %w", err)
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return endpoint{}, fmt.Errorf("порт %q — не число от 0 до 65535", port)
	}
	ep := endpoint{port: uint16(n)}

	switch addr, err := netip.ParseAddr(host); {
	case host == "":
		ep.wildcard = true
	case err == nil:
		addr = addr.Unmap()
		if addr.IsUnspecified() {
			ep.wildcard = true
		} else {
			ep.hosts = []string{addr.String()}
		}
	case strings.EqualFold(host, "localhost"):
		ep.hosts = loopbackHosts
	case hostName(host):
		ep.hosts = []string{strings.ToLower(strings.TrimSuffix(host, "."))}
	default:
		return endpoint{}, errors.New("хост — не IP-адрес и не имя хоста")
	}
	return ep, nil
}

func hostName(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !hostNameRune(r) {
				return false
			}
		}
	}
	return true
}

func hostNameRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_'
}

func (a endpoint) conflicts(b endpoint) bool {
	if a.port == 0 || a.port != b.port {
		return false
	}
	if a.wildcard || b.wildcard {
		return true
	}
	for _, h := range a.hosts {
		for _, g := range b.hosts {
			if h == g {
				return true
			}
		}
	}
	return false
}

func (a endpoint) loopback() bool {
	if a.wildcard || len(a.hosts) == 0 {
		return false
	}
	for _, h := range a.hosts {
		if ip, err := netip.ParseAddr(h); err != nil || !ip.IsLoopback() {
			return false
		}
	}
	return true
}
