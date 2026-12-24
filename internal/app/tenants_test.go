package app

import (
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/config"
)

func TestRunResolvesTenantsFromDatabase(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "tenants.db")
	db := openTenantsFile(t, dsn)
	// Единственный арендатор обслуживает любой запрос независимо от clientId.
	insertTenantRow(t, db, "portal-a", "client-a")
	insertTenantRow(t, db, "portal-b", "client-b")

	out := &syncBuffer{}
	done, cancel := startRun(tenantsRunConfig(t, config.TenantSourceSQL, dsn, "50ms"), nil, out)
	defer cancel()
	waitStarted(t, out)
	address := listenerAddress(t, out)

	assert.Equalf(t, http.StatusOK, publishAs(t, address, "client-a"),
		"арендатор из таблицы обязан обслуживаться наравне с арендатором из [[tenant]]")
	assert.Equalf(t, http.StatusBadRequest, publishAs(t, address, "client-unknown"),
		"неизвестный clientId обязан давать 4036: реестр собран из таблицы")

	cancel()
	require.NoErrorf(t, waitDone(t, done), "остановка процесса обязана завершаться без ошибки")
}

func TestRunReloadsTenantsFromDatabase(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "tenants.db")
	db := openTenantsFile(t, dsn)
	insertTenantRow(t, db, "portal-a", "client-a")
	insertTenantRow(t, db, "portal-b", "client-b")

	out := &syncBuffer{}
	done, cancel := startRun(tenantsRunConfig(t, config.TenantSourceSQL, dsn, "50ms"), nil, out)
	defer cancel()
	waitStarted(t, out)
	address := listenerAddress(t, out)

	require.Equalf(t, http.StatusBadRequest, publishAs(t, address, "client-c"),
		"до появления записи арендатор неизвестен")
	insertTenantRow(t, db, "portal-c", "client-c")

	require.Eventuallyf(t, func() bool { return publishAs(t, address, "client-c") == http.StatusOK },
		3*time.Second, 20*time.Millisecond,
		"арендатор, добавленный в таблицу на работающем процессе, обязан появиться не позже tenants.reload_interval")

	cancel()
	require.NoErrorf(t, waitDone(t, done), "остановка процесса обязана завершаться без ошибки")
}

func TestRunIgnoresConfigTenantsWhenSourceIsSQL(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "tenants.db")
	db := openTenantsFile(t, dsn)
	insertTenantRow(t, db, "portal-a", "client-a")
	insertTenantRow(t, db, "portal-b", "client-b")

	cfg := tenantsRunConfig(t, config.TenantSourceSQL, dsn, "30s")
	cfg.TenantList = []config.Tenant{{ID: "portal-cfg", Key: "ключ", ClientID: "client-cfg", Enabled: true}}

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)
	address := listenerAddress(t, out)

	assert.Equalf(t, http.StatusOK, publishAs(t, address, "client-a"), "арендатор из таблицы обязан обслуживаться")
	assert.Equalf(t, http.StatusBadRequest, publishAs(t, address, "client-cfg"),
		"при source = \"sql\" арендаторы из [[tenant]] не берутся вовсе")

	cancel()
	require.NoErrorf(t, waitDone(t, done), "остановка процесса обязана завершаться без ошибки")
}

func TestRunFailsOnTenantConflictBetweenConfigAndDatabase(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "tenants.db")
	insertTenantRow(t, openTenantsFile(t, dsn), "portal-a", "client-a")

	cfg := tenantsRunConfig(t, config.TenantSourceBoth, dsn, "30s")
	cfg.TenantList = []config.Tenant{{ID: "portal-a", Key: "ключ", Enabled: true}}

	err := runWithin(t, cfg)

	require.Errorf(t, err, "одинаковый id в конфиге и в таблице обязан валить старт")
	assert.Containsf(t, err.Error(), "portal-a", "ошибка обязана называть спорного арендатора: %v", err)
}

// Файловый арендатор исключает отказ из-за пустого набора.
func TestRunFailsOnUnreachableTenantDatabase(t *testing.T) {
	// SQLite создаёт недостающие каталоги, поэтому путь блокирует файл.
	blocked := filepath.Join(t.TempDir(), "file")
	require.NoErrorf(t, os.WriteFile(blocked, []byte("не каталог"), 0o600), "файл на месте каталога записывается")
	cfg := tenantsRunConfig(t, config.TenantSourceBoth, filepath.Join(blocked, "tenants.db"), "30s")
	cfg.TenantList = []config.Tenant{{ID: "portal-cfg", Key: "ключ", Enabled: true}}

	err := runWithin(t, cfg)

	require.Errorf(t, err, "недоступная база арендаторов обязана валить старт")
	assert.Containsf(t, err.Error(), "арендатор", "ошибка обязана называть причину отказа: %v", err)
	assert.NotContainsf(t, err.Error(), "ни один источник не дал арендатора",
		"отказ — недоступная база, а не пустой набор арендаторов: %v", err)
}

func tenantsRunConfig(t *testing.T, source, dsn, reload string) config.Config {
	t.Helper()

	src := `
[server]
mode = "standalone"
shutdown_timeout = "5s"
[store]
driver = "memory"
[tenants]
source = "` + source + `"
dsn = "` + dsn + `"
reload_interval = "` + reload + `"
[[listener]]
address = "127.0.0.1:0"
routes = ["pub"]
[log]
level = "info"
format = "json"
`
	cfg, _, err := config.Parse([]byte(src), func(string) (string, bool) { return "", false })
	require.NoErrorf(t, err, "тестовый конфиг обязан быть валидным")
	return cfg
}

func publishAs(t *testing.T, address, clientID string) int {
	t.Helper()

	resp, err := testClient(t).Post(
		"http://"+address+"/bitrix/pub/?CHANNEL_ID=aa000000000000000000000000000001&clientId="+clientID,
		"text/plain", strings.NewReader("тело"))
	require.NoErrorf(t, err, "маршрут публикации обязан отвечать")
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

func listenerAddress(t *testing.T, out *syncBuffer) string {
	t.Helper()

	address, _ := logRecord(t, out.String(), "слушатель поднят")["address"].(string)
	require.NotEmptyf(t, address, "запись о слушателе обязана нести фактический адрес")
	return address
}

func openTenantsFile(t *testing.T, dsn string) *sql.DB {
	t.Helper()

	db, err := sqlite.Open(t.Context(), dsn, sqlite.Pool{})
	require.NoErrorf(t, err, "тестовая база арендаторов обязана открываться")
	t.Cleanup(func() { require.NoErrorf(t, db.Close(), "база закрывается") })
	require.NoErrorf(t, sqlite.EnsureTenantSchema(t.Context(), db, nil), "схема таблицы арендаторов обязана применяться")
	return db
}

func insertTenantRow(t *testing.T, db *sql.DB, id, clientID string) {
	t.Helper()

	_, err := db.ExecContext(t.Context(),
		`INSERT INTO tenants (id, name, sign_key, algo, hosts, client_id, enabled, publish_auth) `+
			`VALUES (?, '', 'ключ', '', '', ?, 1, 'network')`,
		id, clientID)
	require.NoErrorf(t, err, "вставка арендатора %q обязана пройти", id)
}
