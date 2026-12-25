package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestServeStopsWithZeroOnSigterm(t *testing.T) {
	path := writeConfig(t, `
[server]
mode = "standalone"
shutdown_timeout = "5s"
[[tenant]]
id = "default"
key = "k"
[store]
driver = "memory"
[[listener]]
address = "127.0.0.1:0"
routes = ["sub"]
[log]
level = "info"
format = "json"
[observability]
address = "127.0.0.1:0"
`)
	p := startServe(t, path)
	p.signal(t, syscall.SIGTERM)
	p.waitExit(t, 5*time.Second, "остановка после SIGTERM")
	require.NoErrorf(t, p.err, "по SIGTERM serve обязан выйти с кодом 0, вывод: %q", p.out.String())

	assert.Containsf(t, p.out.String(), "остановка начата", "лог обязан фиксировать начало остановки: %q", p.out.String())
	assert.Containsf(t, p.out.String(), "остановка завершена",
		"лог обязан фиксировать конец остановки: %q", p.out.String())
	for i, line := range strings.Split(strings.TrimSpace(p.out.String()), "\n") {
		assert.Truef(t, json.Valid([]byte(line)), "строка %d лога не является валидным JSON: %q", i, line)
	}
}

// Адресов bitrix-env может не быть на машине теста.
func TestBitrixEnvFragmentCopyWithOwnAddressesBinds(t *testing.T) {
	isolateEnvironment(t)
	addresses := freeAddresses(t, 8)
	t.Setenv("BSPUSH_STORE_DSN", filepath.Join(t.TempDir(), "store.db"))
	t.Setenv("BSPUSH_OBSERVABILITY_ADDRESS", "127.0.0.1:0")
	var lines []string
	next := 0
	for _, line := range strings.Split(string(readRepo(t, "configs", "conf.d", "bitrix-env.toml")), "\n") {
		if strings.HasPrefix(line, `address = "127.0.0.1:`) {
			require.Lessf(t, next, len(addresses), "в фрагменте больше восьми слушателей")
			line = `address = "` + addresses[next] + `"`
			next++
		}
		lines = append(lines, line)
	}
	require.Equalf(t, len(addresses), next, "в фрагменте восемь слушателей на 127.0.0.1")
	fragment := strings.Join(lines, "\n")
	preset := packagedLayout(t, map[string]string{
		"conf.d/bitrix-env.toml": fragment,
		"tenants.d/default.toml": "[[tenant]]\nid = \"default\"\nkey = \"тестовый-ключ-не-короче-32-байт\"\n",
	})

	var out, errOut bytes.Buffer
	code := run([]string{"config", "-config", preset}, &out, &errOut)
	require.Zerof(
		t,
		code,
		"config на конфигурации пакета с копией фрагмента bitrix-env обязан проходить, stderr: %q",
		errOut.String(),
	)
	assert.Emptyf(t, errOut.String(), "предупреждений нет: адрес не wildcard, переменные известны")
	for i, a := range addresses {
		routes := "sub"
		if i >= 6 {
			routes = "pub, rest"
		}
		assert.Containsf(t, out.String(), fmt.Sprintf("listener[%d]: %s — %s\n", i, a, routes),
			"адрес listener[%d] — из копии фрагмента: %q", i, out.String())
	}

	p := startServe(t, preset)
	for _, a := range addresses {
		require.Eventuallyf(t, func() bool {
			conn, err := net.Dial("tcp", a)
			if err != nil {
				return false
			}
			_ = conn.Close()
			return true
		}, 5*time.Second, 10*time.Millisecond, "слушатель %s обязан принимать соединения, вывод: %q", a, p.out.String())
	}
	p.signal(t, syscall.SIGTERM)
	p.waitExit(t, 15*time.Second, "остановка после SIGTERM")
	require.NoErrorf(t, p.err, "serve обязан остановиться с кодом 0, вывод: %q", p.out.String())
}

func freeAddresses(t *testing.T, n int) []string {
	t.Helper()
	out := make([]string, 0, n)
	for range n {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoErrorf(t, err, "свободный порт")
		out = append(out, ln.Addr().String())
		require.NoError(t, ln.Close())
	}
	return out
}

// Переменные BSPUSH_ разработчика иначе влияют на результаты тестов.
func isolateEnvironment(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		name, value, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "BSPUSH_") {
			t.Setenv(name, value)
			require.NoErrorf(t, os.Unsetenv(name), "снять переменную %s", name)
		}
	}
}
