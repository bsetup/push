package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// twoListeners — конфигурация с двумя слушателями на названных адресах.
func twoListeners(a, b string) string {
	return "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[observability]\naddress=\"\"\n" +
		"[[listener]]\naddress=\"" + a + "\"\nroutes=[\"sub\"]\n" +
		"[[listener]]\naddress=\"" + b + "\"\nroutes=[\"sub\"]\n"
}

// Конфликт биндинга виден без сети: литералы IP приводятся к одному виду,
// localhost означает петлевые адреса, wildcard занимает порт на всех адресах
// обоих семейств — net.Listen на 0.0.0.0 открывает сокет двойного стека
// (П8-02). Имена, кроме localhost, не разрешаются — config работает и там,
// где DNS установки недоступен (FR-49), — и сравниваются строкой без учёта
// регистра.
func TestListenerAddressesConflictAfterNormalization(t *testing.T) {
	cases := []struct {
		a, b     string
		conflict bool
	}{
		{"127.0.0.1:18081", "localhost:18081", true},
		{"[::1]:18081", "localhost:18081", true},
		{"LOCALHOST:18081", "127.0.0.1:18081", true},
		{"[::ffff:127.0.0.1]:18081", "127.0.0.1:18081", true},
		{"0.0.0.0:18081", "10.0.0.5:18081", true},
		{"[::]:18081", "127.0.0.1:18081", true},
		{":18081", "[::1]:18081", true},
		{"0.0.0.0:18081", "[::]:18081", true},
		{"Push.Example:18081", "push.example:18081", true},
		{"127.0.0.1:18081", "127.0.0.2:18081", false},
		{"127.0.0.1:18081", "127.0.0.1:18082", false},
		{"0.0.0.0:0", "0.0.0.0:0", false},
		{"a.example:18081", "b.example:18081", false},
		{"localhost:18081", "10.0.0.5:18081", false},
	}
	for _, c := range cases {
		t.Run(c.a+" и "+c.b, func(t *testing.T) {
			_, _, err := Parse([]byte(twoListeners(c.a, c.b)), noEnv)

			if !c.conflict {
				require.NoErrorf(t, err, "%s и %s друг другу не мешают", c.a, c.b)
				return
			}
			require.Errorf(t, err, "%s и %s занимают один порт", c.a, c.b)
			assert.Containsf(t, err.Error(), "конфликт биндинга", "отказ обязан называть причину: %v", err)
		})
	}
}

// Адрес — host:port с числовым портом от 0 до 65535 и хостом, который
// является IP-литералом или именем по правилам DNS. Имя службы вместо порта
// net.Listen смотрел бы в /etc/services, а хост с пробелом отдал бы резолверу.
func TestListenerAddressGrammar(t *testing.T) {
	rejected := map[string]string{
		"127.0.0.1:http":   "не число",
		"127.0.0.1:-1":     "не число",
		"127.0.0.1:65536":  "не число",
		"127.0.0.1":        "host:port",
		"bad host:18081":   "не IP-адрес и не имя хоста",
		"a/b:18081":        "не IP-адрес и не имя хоста",
		"-bad.example:1":   "не IP-адрес и не имя хоста",
		"[127.0.0.1:18081": "host:port",
	}
	for address, want := range rejected {
		t.Run("отказ "+address, func(t *testing.T) {
			_, _, err := Parse([]byte(twoListeners(address, "127.0.0.1:0")), noEnv)

			require.Errorf(t, err, "адрес %q обязан отвергаться", address)
			assert.Containsf(t, err.Error(), want, "отказ по адресу %q обязан объяснять причину: %v", address, err)
			assert.Containsf(t, err.Error(), "listener[0].address", "отказ обязан называть ключ: %v", err)
		})
	}

	for _, address := range []string{"[::1]:0", "localhost:0", "push-1.internal:9010", "bspush_sub:8010",
		":0", "[fe80::1%lo0]:9010", "127.0.0.1:65535"} {
		t.Run("принят "+address, func(t *testing.T) {
			_, _, err := Parse([]byte(twoListeners(address, "127.0.0.1:0")), noEnv)

			require.NoErrorf(t, err, "адрес %q обязан приниматься", address)
		})
	}
}

// Служебный слушатель — такой же адрес: неразбираемый отвергается, а
// пустой означает, что служебного слушателя нет вовсе.
func TestObservabilityAddressIsChecked(t *testing.T) {
	src := "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[observability]\naddress=\"9090\"\n"

	_, _, err := Parse([]byte(src), noEnv)

	require.Errorf(t, err, "адрес без хоста и двоеточия обязан отвергаться")
	assert.Containsf(t, err.Error(), `observability.address = "9090"`, "отказ обязан называть ключ: %v", err)

	_, _, err = Parse([]byte("[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n[observability]\naddress=\"\"\n"), noEnv)
	require.NoErrorf(t, err, "пустой observability.address — служебного слушателя нет, это не ошибка")
}

// Маршрут, повторённый в routes одного слушателя, — опечатка; один маршрут
// на нескольких слушателях — законная топология (пресет bitrix-env).
func TestRepeatedRouteWithinListenerIsRejected(t *testing.T) {
	src := "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n" +
		"[[listener]]\naddress=\"127.0.0.1:0\"\nroutes=[\"sub\",\"pub\",\"sub\"]\n"
	_, _, err := Parse([]byte(src), noEnv)
	require.Errorf(t, err, "повтор маршрута в одном слушателе обязан отвергаться")
	assert.Containsf(t, err.Error(), `listener[0]: маршрут "sub" повторён`, "отказ обязан называть маршрут: %v", err)

	src = "[security]\nkey=\"k\"\n[store]\ndsn=\"/tmp/s.db\"\n" +
		"[[listener]]\naddress=\"127.0.0.1:0\"\nroutes=[\"sub\"]\n[[listener]]\naddress=\"127.0.0.1:0\"\nroutes=[\"sub\"]\n"
	_, _, err = Parse([]byte(src), noEnv)
	require.NoErrorf(t, err, "один маршрут на двух слушателях — законная топология")
}
