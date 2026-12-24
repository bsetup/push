package app

import (
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refusedBind — отказ bind так, как его отдаёт net.ListenConfig.Listen:
// ошибка системного вызова в net.OpError.
func refusedBind(errno syscall.Errno) error {
	return &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", errno)}
}

// Порт ниже 1024, не открытый за нехваткой прав, — отказ с подсказкой
// дроп-ина CAP_NET_BIND_SERVICE: юнит пакета этого права не имеет (NFR-36),
// и без подсказки «permission denied» читается как поломка пакета. Занятый
// порт и порт от 1024 подсказки не получают — дело не в праве. Сам отказ
// остаётся в цепочке: errors.Is видит EACCES и с подсказкой.
func TestListenRefusalOnPrivilegedPortSuggestsDropIn(t *testing.T) {
	cases := map[string]struct {
		address string
		err     error
		hinted  bool
	}{
		"443 без права":                 {"0.0.0.0:443", refusedBind(syscall.EACCES), true},
		"loopback 880 без права":        {"127.0.0.1:880", refusedBind(syscall.EACCES), true},
		"IPv6 443 без права":            {"[::]:443", refusedBind(syscall.EACCES), true},
		"8443 без права — порт от 1024": {"0.0.0.0:8443", refusedBind(syscall.EACCES), false},
		"1024 без права — уже не ниже":  {"0.0.0.0:1024", refusedBind(syscall.EACCES), false},
		"443 занят":                     {"0.0.0.0:443", refusedBind(syscall.EADDRINUSE), false},
		"порт 0 — случайный":            {"127.0.0.1:0", refusedBind(syscall.EACCES), false},
		"адрес не разбирается":          {"443", refusedBind(syscall.EACCES), false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got := privilegedPortHint(c.address, c.err)

			require.ErrorIsf(t, got, c.err, "%s: исходный отказ остаётся в цепочке", name)
			if !c.hinted {
				assert.Equalf(t, c.err, got, "%s: отказ без подсказки — как есть", name)
				return
			}
			for _, want := range []string{
				"permission denied", "AmbientCapabilities=CAP_NET_BIND_SERVICE",
				"CapabilityBoundingSet=CAP_NET_BIND_SERVICE", "site/content/docs/deployment/systemd.md",
			} {
				assert.Containsf(t, got.Error(), want, "%s: подсказка называет %q: %v", name, want, got)
			}
		})
	}
}
