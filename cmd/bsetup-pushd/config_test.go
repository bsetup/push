package main

import (
	"bytes"
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// FR-49 в полной форме: config печатает не имена драйверов из файла, а тот
// набор, к которому процесс фактически подключится, — вместе с адресом. Пароль
// из строки подключения при этом наружу не выходит (NFR-22).
func TestConfigPrintsDriverAddressesWithoutSecrets(t *testing.T) {
	path := writeConfig(t, `
[server]
mode = "single"
[security]
key = "k"
[store]
driver = "redis"
dsn = "redis://bs:s3cr3t@10.0.0.1:6379/0"
[bus]
driver = "local"
[presence]
driver = "sql"
dsn = "bs:s3cr3t@tcp(10.0.0.1:3306)/push"
[tenants]
source = "both"
dsn = "bs:s3cr3t@tcp(10.0.0.1:3306)/push"
`)
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-config", path}, &out, &errOut)

	require.Zerof(t, code, "config обязан проходить, stderr: %q", errOut.String())
	assert.Containsf(t, out.String(), "store: redis (dsn: redis://bs:[скрыто]@10.0.0.1:6379/0)",
		"store обязан печататься с адресом: %q", out.String())
	assert.Containsf(t, out.String(), "presence: sql (dsn: bs:[скрыто]@tcp(10.0.0.1:3306)/push)",
		"presence обязан печататься с адресом: %q", out.String())
	assert.Containsf(t, out.String(), "арендаторы: both (dsn: bs:[скрыто]@tcp(10.0.0.1:3306)/push)",
		"источник арендаторов — часть итогового набора: %q", out.String())
	assert.NotContainsf(t, out.String()+errOut.String(), "s3cr3t",
		"пароль строки подключения не должен появляться в выводе (NFR-22)")
}

// Драйвер без строки подключения печатается без неё: скобка с пустым адресом
// означала бы, что адрес забыли задать.
func TestConfigPrintsDriverWithoutDSNPlain(t *testing.T) {
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-config", "../../configs/dev.toml"}, &out, &errOut)

	require.Zerof(t, code, "config на dev.toml обязан проходить, stderr: %q", errOut.String())
	assert.Containsf(t, out.String(), "bus: local\n", "bus без dsn печатается одним именем: %q", out.String())
	assert.Containsf(t, out.String(), "presence: memory\n", "presence без dsn печатается одним именем: %q", out.String())
}

// Критерий шага 14: config печатает набор драйверов, не открывая сетевых
// портов и не подключаясь к драйверам. Адреса слушателей заняты самим тестом —
// попытка их занять дала бы отказ; строки подключения указывают в никуда —
// попытка подключиться дала бы отказ или зависание.
func TestConfigNeitherBindsNorDialsAnything(t *testing.T) {
	listener := hold(t)
	service := hold(t)
	path := writeConfig(t, fmt.Sprintf(`
[server]
mode = "cluster"
[security]
key = "k"
[store]
driver = "redis"
dsn = "redis://127.0.0.1:1/0"
[bus]
driver = "redis"
dsn = "redis://127.0.0.1:1/0"
[presence]
driver = "redis"
dsn = "redis://127.0.0.1:1/0"
[[listener]]
address = %q
routes = ["sub"]
[observability]
address = %q
`, listener, service))
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-config", path}, &out, &errOut)

	require.Zerof(t, code, "config на занятых адресах и недоступных драйверах обязан проходить, stderr: %q", errOut.String())
	assert.Containsf(t, out.String(), "store: redis", "набор драйверов обязан печататься: %q", out.String())
}

// hold занимает адрес на время теста и возвращает его: проверяемое поведение —
// «config этот адрес не трогает», и доказывает его именно занятость.
func hold(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoErrorf(t, err, "занять адрес для проверки")
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}
