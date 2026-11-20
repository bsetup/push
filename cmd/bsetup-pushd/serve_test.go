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

// syncBuffer — потокобезопасный буфер: serve пишет лог из горутины Run,
// тест читает из своей.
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

// serve поднимает процесс, применяет конфиг и ждёт сигнала; по SIGTERM он
// завершается с кодом 0. Журнал json содержит записи «остановка начата» и
// «остановка завершена», и каждая его строка — валидный JSON.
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
	out, errOut := &syncBuffer{}, &syncBuffer{}
	done := make(chan int, 1)
	go func() { done <- run([]string{"serve", "-config", path}, out, errOut) }()

	require.Eventuallyf(t, func() bool { return strings.Contains(out.String(), "процесс запущен") },
		5*time.Second, 10*time.Millisecond, "serve обязан сообщить о запуске записью «процесс запущен»")

	require.NoErrorf(t, syscall.Kill(os.Getpid(), syscall.SIGTERM), "отправка SIGTERM самому себе")

	select {
	case code := <-done:
		require.Zerof(t, code, "по SIGTERM serve обязан выйти с кодом 0, stderr: %q, лог: %q", errOut.String(), out.String())
	case <-time.After(5 * time.Second):
		t.Fatalf("serve не завершился за 5 секунд после SIGTERM, лог: %q", out.String())
	}

	assert.Containsf(t, out.String(), "остановка начата", "лог обязан фиксировать начало остановки: %q", out.String())
	assert.Containsf(t, out.String(), "остановка завершена", "лог обязан фиксировать конец остановки: %q", out.String())
	for i, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		assert.Truef(t, json.Valid([]byte(line)), "строка %d лога не является валидным JSON: %q", i, line)
	}
}

// Конфигурация пакета с копией фрагмента bitrix-env, где адреса слушателей
// заменены на WS_HOST, как велит комментарий фрагмента, проходит config и
// биндится всеми восемью слушателями. В копии стоят адреса петли со
// свободными портами: на машине теста может не быть ни внутреннего адреса, ни
// свободных портов 8010–8015 и 9010–9011. Проверяется, что адрес копии
// доходит до каждого слушателя.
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

	log, serveErr := &syncBuffer{}, &syncBuffer{}
	done := make(chan int, 1)
	go func() { done <- run([]string{"serve", "-config", preset}, log, serveErr) }()
	for _, a := range addresses {
		require.Eventuallyf(t, func() bool {
			conn, err := net.Dial("tcp", a)
			if err != nil {
				return false
			}
			_ = conn.Close()
			return true
		}, 5*time.Second, 10*time.Millisecond, "слушатель %s обязан принимать соединения, stderr: %q", a, serveErr.String())
	}
	require.NoErrorf(t, syscall.Kill(os.Getpid(), syscall.SIGTERM), "отправка SIGTERM самому себе")
	select {
	case code := <-done:
		require.Zerof(t, code, "serve обязан остановиться с кодом 0, stderr: %q", serveErr.String())
	case <-time.After(15 * time.Second):
		t.Fatalf("serve не остановился за 15 секунд, лог: %q", log.String())
	}
}

// freeAddresses выдаёт n адресов петли со свободными портами: порт занимается
// и тут же отпускается.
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

// isolateEnvironment снимает на время теста все переменные BSPUSH_ окружения
// разработчика (BSPUSH_LOAD_* нагрузочного сценария и прочие): тест,
// утверждающий «предупреждений нет», иначе зависел бы от shell, в котором его
// запустили. t.Setenv запоминает значение и вернёт его на t.Cleanup, а снимает
// переменную os.Unsetenv.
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
