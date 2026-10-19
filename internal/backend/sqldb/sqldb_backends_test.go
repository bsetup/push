//go:build backends

// Тесты драйвера sqldb против живых СУБД идут за тегом сборки backends: адреса
// — в TEST_MYSQL_DSN и TEST_POSTGRES_DSN, отдельном пространстве имён от
// BSPUSH_* (это адреса тестовых инстансов, а не переопределение конфигурации).
// Двойной барьер — тег и переменная — описан в docs/development.md §5: обычный
// цикл разработки не требует ни сети, ни живых сервисов вовсе.
package sqldb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"strconv"
	"sync/atomic"
	"testing"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/presencetest"
	"bsetup-push/internal/backend/storetest"
)

const (
	mysqlDSNEnv    = "TEST_MYSQL_DSN"
	postgresDSNEnv = "TEST_POSTGRES_DSN"
)

// seq различает пространства данных внутри одного прогона: контрактные наборы
// требуют пустого хранилища на каждый вызов фабрики, а инстанс СУБД у всего
// прогона один.
var seq atomic.Int64

// space — пустое пространство данных на живой СУБД: у MySQL это отдельная база,
// у PostgreSQL — отдельная схема (создать схему много дешевле, чем базу).
// Отдаёт строку подключения, которая в это пространство и смотрит; уборка — на
// t.Cleanup.
type space func(t *testing.T) string

// requireEnv отдаёт адрес тестового инстанса или пропускает тест: make
// test/backends гоняют и тогда, когда под рукой не все сервисы сразу.
func requireEnv(t *testing.T, name string) string {
	t.Helper()
	dsn := os.Getenv(name)
	if dsn == "" {
		t.Skipf("%s не задан: тест драйвера sqldb требует живого инстанса", name)
	}
	return dsn
}

// runTag различает прогоны: пакеты тестов Go идут отдельными процессами
// параллельно, а инстанс СУБД у них один, и счётчик seq в каждом процессе
// начинается с единицы. Остаток упавшего прогона тоже не должен мешать
// следующему (П5-19).
var runTag = func() string {
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}()

// spaceName — имя базы или схемы теста. Всё, кроме букв, цифр и подчёркивания,
// в именах СУБД пришлось бы экранировать, поэтому имя собирается из метки
// прогона и счётчика, а не из имени теста: у подтестов контракта оно русское и
// с пробелами. Имя короткое: из него же собирается имя пользователя MySQL, а
// у того предел — 32 символа.
func spaceName() string {
	return "bspush_t_" + runTag + "_" + strconv.FormatInt(seq.Add(1), 10)
}

// freshMySQL заводит отдельную базу и отдаёт строку подключения к ней.
func freshMySQL(t *testing.T) string {
	t.Helper()

	base := requireEnv(t, mysqlDSNEnv)
	cfg, err := gomysql.ParseDSN(base)
	require.NoErrorf(t, err, "адрес %s обязан разбираться драйвером go-sql-driver/mysql", mysqlDSNEnv)

	admin, err := sql.Open("mysql", base)
	require.NoError(t, err)
	defer func() { _ = admin.Close() }()

	name := spaceName()
	_, err = admin.ExecContext(t.Context(), "CREATE DATABASE "+name)
	require.NoErrorf(t, err, "создание тестовой базы %s обязано пройти", name)
	t.Cleanup(func() { dropSpace(t, "mysql", base, "DROP DATABASE IF EXISTS "+name) })

	cfg.DBName = name
	return cfg.FormatDSN()
}

// freshPostgres заводит отдельную схему и отдаёт строку подключения, у которой
// эта схема стоит в search_path.
func freshPostgres(t *testing.T) string {
	t.Helper()

	base := requireEnv(t, postgresDSNEnv)
	u, err := url.Parse(base)
	require.NoErrorf(t, err, "адрес %s обязан разбираться как URL", postgresDSNEnv)

	admin, err := sql.Open("pgx", base)
	require.NoError(t, err)
	defer func() { _ = admin.Close() }()

	name := spaceName()
	_, err = admin.ExecContext(t.Context(), "CREATE SCHEMA "+name)
	require.NoErrorf(t, err, "создание тестовой схемы %s обязано пройти", name)
	t.Cleanup(func() { dropSpace(t, "pgx", base, "DROP SCHEMA IF EXISTS "+name+" CASCADE") })

	q := u.Query()
	q.Set("search_path", name)
	u.RawQuery = q.Encode()
	return u.String()
}

// dropSpace убирает за тестом. Контекст здесь свой, а не t.Context(): уборка
// идёт на t.Cleanup, а контекст теста к этому моменту уже отменён.
func dropSpace(t *testing.T, driver, dsn, stmt string) {
	t.Helper()

	db, err := sql.Open(driver, dsn)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	_, err = db.ExecContext(context.Background(), stmt)
	require.NoErrorf(t, err, "уборка тестового пространства обязана пройти: %s", stmt)
}

// liveDialects — диалекты, у которых есть живой сервер. Имя подтеста совпадает
// с именем драйвера в конфигурации, чтобы по красному было видно, какая СУБД
// не сошлась.
func liveDialects() map[string]space {
	return map[string]space{
		DriverMySQL:    freshMySQL,
		DriverPostgres: freshPostgres,
	}
}

// Доступность порта спрашивается у живой СУБД: /readyz, отвечающий из драйвера,
// был бы зелёным и при выключенном сервере (NFR-17).
func TestDriversReportAvailabilityOfLiveDatabase(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			dsn := fresh(t)
			st := newTestStore(t, driver, dsn, storetest.Options{})
			pr := newTestPresence(t, dsn, presencetest.Options{})

			require.NoErrorf(t, st.Ping(t.Context()), "живая СУБД обязана считаться доступным хранилищем")
			require.NoErrorf(t, pr.Ping(t.Context()), "живая СУБД обязана считаться доступным присутствием")

			// Закрытый пул проверяется на отдельном экземпляре: закрыть тот,
			// что уберёт t.Cleanup, значит закрыть его дважды.
			closed := newTestStore(t, driver, dsn, storetest.Options{})
			require.NoError(t, closed.Close())
			require.Errorf(t, closed.Ping(t.Context()), "закрытый пул доступным считаться не может")
		})
	}
}
