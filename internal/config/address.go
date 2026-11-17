package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// Адреса слушателей: разбор и сравнение без сети. config обязан работать на
// машине, с которой ни DNS, ни адреса установки могут быть недоступны (FR-49),
// поэтому имена здесь не разрешаются: литералы IP приводятся к одному виду,
// localhost означает петлевые адреса, а прочие имена сравниваются строкой
// без учёта регистра. Конфликт двух разных имён одного хоста поймает биндинг
// при старте — явной ошибкой «address already in use».

// endpoint — адрес слушателя: какие адреса он занимает и на каком порту.
type endpoint struct {
	// hosts — занятые адреса в сравнимом виде; пусто у wildcard.
	hosts    []string
	wildcard bool
	port     uint16
}

// loopbackHosts — то, что занимает localhost: Go разрешает имя сам и берёт
// один из петлевых адресов, и какой именно, заранее не сказать.
var loopbackHosts = []string{"127.0.0.1", "::1"}

// parseEndpoint разбирает адрес вида host:port. Порт — число от 0 до 65535:
// имя службы вроде «http» net.Listen принял бы, но смотрел бы его в
// /etc/services, и порт в конфигурации переставал бы читаться как порт.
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

// hostName отвечает, записано ли имя хоста по правилам DNS: метки из букв,
// цифр, «-» и «_» (имена служб Docker), не длиннее 63 символов, всё имя — не
// длиннее 253. Пробел или «/» в имени net.Listen отдал бы резолверу, и
// опечатка стала бы запросом в DNS.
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

// conflicts отвечает, помешают ли два адреса друг другу при биндинге. Нулевой
// порт не конфликтует никогда — его выдаёт ядро, и выдаёт разным. Wildcard
// занимает порт на всех адресах обоих семейств: net.Listen на 0.0.0.0 открывает
// сокет двойного стека, поэтому 0.0.0.0:80 мешает и [::1]:80.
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

// loopback отвечает, занимает ли адрес только петлевые адреса: 127.0.0.0/8,
// ::1 и localhost. Wildcard и имя хоста петлевыми не считаются: wildcard
// открыт всем сетям, а имя без DNS не разрешить (FR-49).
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
