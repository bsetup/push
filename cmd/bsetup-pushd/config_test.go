package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// FR-49: config печатает итоговый набор драйверов и источник арендаторов
// вместе с адресом. Пароль из строки подключения наружу не выходит (NFR-22).
func TestConfigPrintsDriverAddressesWithoutSecrets(t *testing.T) {
	path := writeConfig(t, `
[server]
mode = "single"
[[tenant]]
id = "default"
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

// Форма ключ=значение libpq — поддерживаемый адрес PostgreSQL у всех трёх
// SQL-потребителей, и config его принимает. Пароль при этом не печатается
// (NFR-22).
func TestConfigAcceptsPostgresKeyValueForAllSQLConsumers(t *testing.T) {
	path := writeConfig(t, `
[server]
mode = "single"
[[tenant]]
id = "default"
key = "k"
[store]
driver = "postgres"
dsn = "host=db port=5432 user=push password=STOREPW dbname=push"
[bus]
driver = "local"
[presence]
driver = "sql"
dsn = "host=db port=5432 user=push password=PRESENCEPW dbname=push"
[tenants]
source = "both"
dsn = "host=db port=5432 user=push password=TENANTSPW dbname=push"
`)
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-config", path}, &out, &errOut)

	require.Zerof(t, code, "config обязан принимать форму ключ=значение, stderr: %q", errOut.String())
	assert.Containsf(t, out.String(), "store: postgres", "хранилище печатается: %q", out.String())
	assert.Containsf(t, out.String(), "presence: sql", "присутствие печатается: %q", out.String())
	for _, secret := range []string{"STOREPW", "PRESENCEPW", "TENANTSPW"} {
		assert.NotContainsf(t, out.String()+errOut.String(), secret, "пароль формы ключ=значение не печатается: %q", secret)
	}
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

// Шина redis печатается со сроком хранения потока (ADR-0080): ключ приходит и
// файлом, и окружением, и по основному файлу не видно, с каким сроком
// стартует процесс. У шины local срока нет — TestConfigPrintsDriverWithoutDSNPlain.
func TestConfigPrintsRedisBusRetention(t *testing.T) {
	path := writeConfig(t, `
[server]
mode = "single"
[[tenant]]
id = "default"
key = "k"
[store]
dsn = "/var/lib/bsetup-pushd/push.db"
[bus]
dsn = "redis://10.0.0.1:6379/0"
retention = "10m"
[presence]
dsn = "redis://10.0.0.1:6379/0"
`)
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-config", path}, &out, &errOut)

	require.Zerof(t, code, "config обязан проходить, stderr: %q", errOut.String())
	assert.Containsf(t, out.String(), "bus: redis (dsn: redis://10.0.0.1:6379/0, retention: 10m0s)\n",
		"шина redis обязана печататься со сроком хранения потока: %q", out.String())
	assert.Containsf(t, out.String(), "presence: redis (dsn: redis://10.0.0.1:6379/0)\n",
		"у присутствия срока хранения нет: %q", out.String())
}

// config печатает набор драйверов, не открывая сетевых портов и не
// подключаясь к драйверам. Адреса слушателей заняты самим тестом, и попытка
// их занять дала бы отказ; строки подключения указывают в никуда, и попытка
// подключиться дала бы отказ или зависание.
func TestConfigNeitherBindsNorDialsAnything(t *testing.T) {
	listener := hold(t)
	service := hold(t)
	path := writeConfig(t, fmt.Sprintf(`
[server]
mode = "cluster"
[[tenant]]
id = "default"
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

	require.Zerof(
		t,
		code,
		"config на занятых адресах и недоступных драйверах обязан проходить, stderr: %q",
		errOut.String(),
	)
	assert.Containsf(t, out.String(), "store: redis", "набор драйверов обязан печататься: %q", out.String())
}

// hold занимает адрес на время теста и возвращает его. Занятость доказывает,
// что config адрес не трогает: попытка занять его дала бы отказ.
func hold(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoErrorf(t, err, "занять адрес для проверки")
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}

// config печатает адреса, которые процесс займёт: каждый слушатель с его
// маршрутами и служебный слушатель — после всех слоёв, в том числе
// окружения. Адрес, переопределённый переменной, по файлу не узнать. Пустой
// адрес служебного слушателя печатается как «выключен», а слушатели по
// умолчанию печатаются так же, как заданные.
func TestConfigPrintsListenerAddresses(t *testing.T) {
	cert, key := tlsFiles(t)
	path := writeConfig(t, fmt.Sprintf(`
[[tenant]]
id = "default"
key = "k"
[store]
driver = "memory"
[[listener]]
address = "127.0.0.1:18080"
routes = ["sub"]
[listener.tls]
cert_file = %q
key_file = %q
[[listener]]
address = "127.0.0.1:19010"
routes = ["pub", "rest"]
[observability]
address = "127.0.0.1:19090"
`, cert, key))
	t.Setenv("BSPUSH_LISTENER_1_ADDRESS", "127.0.0.1:19011")
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-config", path}, &out, &errOut)

	require.Zerof(t, code, "config обязан проходить, stderr: %q", errOut.String())
	assert.Containsf(t, out.String(), "listener[0]: 127.0.0.1:18080 — sub, TLS\n", "слушатель с TLS: %q", out.String())
	assert.Containsf(t, out.String(), "listener[1]: 127.0.0.1:19011 — pub, rest\n",
		"адрес слушателя — из окружения, а не из файла: %q", out.String())
	assert.Containsf(t, out.String(), "observability: 127.0.0.1:19090\n", "служебный слушатель: %q", out.String())

	path = writeConfig(t, oneTenant+"[store]\ndriver = \"memory\"\n[observability]\naddress = \"\"\n")
	out.Reset()
	require.Zero(t, run([]string{"config", "-config", path}, &out, &errOut))
	assert.Containsf(
		t,
		out.String(),
		"observability: выключен\n",
		"пустой адрес — служебного слушателя нет: %q",
		out.String(),
	)
	assert.Containsf(
		t,
		out.String(),
		"listener[0]: 0.0.0.0:8080 — sub\n",
		"слушатели по умолчанию тоже печатаются: %q",
		out.String(),
	)
}

// tlsFiles выписывает самоподписанную пару: config проверяет, что она
// загружается.
func tlsFiles(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(priv)
	require.NoError(t, err)
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))
	return certFile, keyFile
}

// Отказ конфигурации печатается вместе с предупреждением о переменной с
// опечаткой: оператору, у которого ключ «не задан», нужна эта строка
// (loadConfig).
func TestConfigRefusalShowsUnknownEnvironmentVariable(t *testing.T) {
	path := writeConfig(t, "[store]\ndriver = \"memory\"\n")
	t.Setenv("BSPUSH_SECURTY_KEY", "ключ-портала")
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-config", path}, &out, &errOut)

	require.Equalf(t, 1, code, "конфигурация без ключа отвергается, stdout: %q", out.String())
	assert.Containsf(t, errOut.String(), "NFR-18", "отказ печатается: %q", errOut.String())
	assert.Containsf(t, errOut.String(), "предупреждение: переменная окружения BSPUSH_SECURTY_KEY",
		"и предупреждение об опечатке: %q", errOut.String())
}
