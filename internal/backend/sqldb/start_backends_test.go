//go:build backends

package sqldb

import (
	"context"
	"io"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storestress"
	"bsetup-push/internal/channel"
)

// Недоступная при старте СУБД — не отказ: хранилище и присутствие
// собираются, отвечают отказом на операции и проверку готовности, а работы
// старта — связь и миграцию схемы — исполняют при первой удачной связи
// (ADR-0035, П8-13). На коде до шага 18 MySQL и PostgreSQL отказывали при
// старте, а Redis — нет.
func TestUnreachableDatabaseIsPreparedOnFirstContact(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			dsn := fresh(t)
			fw := newForwarder(t, dsn, driver)

			st, err := NewStore(t.Context(), StoreOptions{Driver: driver, DSN: fw.dsn, OpTimeout: time.Second})
			require.NoErrorf(t, err, "%s: недоступная при старте СУБД не отказ", driver)
			t.Cleanup(func() { _ = st.Close() })
			pr, err := NewPresence(t.Context(), PresenceOptions{DSN: fw.dsn, OpTimeout: time.Second})
			require.NoErrorf(t, err, "%s: недоступная при старте СУБД не отказ и для присутствия", driver)
			t.Cleanup(func() { _ = pr.Close() })

			require.Errorf(t, st.Ping(t.Context()), "%s: недоступное хранилище не готово", driver)
			_, err = storestress.Publish(t.Context(), st, "portal", "m", 0)
			require.Errorf(t, err, "%s: выдача mid без СУБД обязана отказывать", driver)

			fw.repair()

			require.Eventuallyf(t, func() bool { return st.Ping(t.Context()) == nil }, 10*time.Second, 50*time.Millisecond,
				"%s: хранилище обязано стать готовым, как только СУБД ответила", driver)
			_, err = storestress.Publish(t.Context(), st, "portal", "m", 0)
			require.NoErrorf(t, err, "%s: схема хранилища обязана заводиться при первой удачной связи", driver)
			ref := []channel.Ref{{Private: mustChannelID(t, "aa000000000000000000000000000001")}}
			require.Eventuallyf(t, func() bool { return pr.Touch(t.Context(), "portal", ref) == nil },
				10*time.Second, 50*time.Millisecond, "%s: схема присутствия обязана заводиться при первой удачной связи", driver)
		})
	}
}

// Отказ конфигурации, найденный после старта, не выясняется на каждой
// операции заново, а становится ответом порта до перезапуска: работать с
// такой базой нельзя, и спрашивать её снова незачем (ADR-0035).
func TestRefusalFoundAfterStartupIsKept(t *testing.T) {
	cfg, err := gomysql.ParseDSN(freshMySQL(t))
	require.NoErrorf(t, err, "строка подключения обязана разбираться")
	admin := openAdmin(t, "mysql", requireEnv(t, mysqlDSNEnv))
	user := "dml_" + cfg.DBName
	execAdmin(t, admin, "DROP USER IF EXISTS '"+user+"'@'%'")
	execAdmin(t, admin, "CREATE USER '"+user+"'@'%' IDENTIFIED BY 'pw'")
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), "DROP USER IF EXISTS '"+user+"'@'%'") })
	execAdmin(t, admin, "GRANT SELECT, INSERT, UPDATE, DELETE ON "+cfg.DBName+".* TO '"+user+"'@'%'")
	cfg.User, cfg.Passwd = user, "pw"
	fw := newForwarder(t, cfg.FormatDSN(), DriverMySQL)

	st, err := NewStore(t.Context(), StoreOptions{Driver: DriverMySQL, DSN: fw.dsn, OpTimeout: time.Second})
	require.NoErrorf(t, err, "недоступная при старте СУБД не отказ")
	t.Cleanup(func() { _ = st.Close() })
	fw.repair()

	var first error
	require.Eventuallyf(t, func() bool {
		first = st.Ping(t.Context())
		return first != nil && isRefusal(first)
	}, 10*time.Second, 50*time.Millisecond, "пустая схема без прав на DDL обязана дать отказ конфигурации")
	require.ErrorContainsf(t, first, "прав на DDL", "отказ обязан называть причину: %v", first)

	// Связь рвётся: драйвер, спросивший бы СУБД снова, ответил бы теперь
	// недоступностью, а не тем же отказом.
	fw.cut()
	assert.Equalf(t, first, st.Ping(t.Context()),
		"отказ конфигурации запоминается до перезапуска, а не выясняется у СУБД заново")
}

// forwarder — TCP-посредник между драйвером и СУБД: начинает в разрыве
// (соединения принимаются и тут же закрываются) и умеет связь восстановить.
type forwarder struct {
	dsn    string
	target string
	ln     net.Listener

	mu     sync.Mutex
	broken bool
	conns  []net.Conn
}

func newForwarder(t *testing.T, dsn, driver string) *forwarder {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoErrorf(t, err, "посредник обязан открывать слушатель")
	t.Cleanup(func() { _ = ln.Close() })

	fw := &forwarder{ln: ln, broken: true}
	if driver == DriverMySQL {
		cfg, err := gomysql.ParseDSN(dsn)
		require.NoErrorf(t, err, "строка подключения обязана разбираться")
		fw.target, cfg.Addr = cfg.Addr, ln.Addr().String()
		fw.dsn = cfg.FormatDSN()
	} else {
		u, err := url.Parse(dsn)
		require.NoErrorf(t, err, "строка подключения обязана разбираться")
		fw.target, u.Host = u.Host, ln.Addr().String()
		fw.dsn = u.String()
	}
	go fw.serve()
	return fw
}

func (f *forwarder) repair() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broken = false
}

// cut рвёт связь: открытые соединения закрываются, новые не обслуживаются.
func (f *forwarder) cut() {
	f.mu.Lock()
	f.broken = true
	conns := f.conns
	f.conns = nil
	f.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (f *forwarder) serve() {
	for {
		client, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		broken := f.broken
		f.mu.Unlock()
		if broken {
			_ = client.Close()
			continue
		}
		upstream, err := net.Dial("tcp", f.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		f.mu.Lock()
		f.conns = append(f.conns, client, upstream)
		f.mu.Unlock()
		go relay(client, upstream)
		go relay(upstream, client)
	}
}

func relay(dst, src net.Conn) {
	_, _ = io.Copy(dst, src)
	_ = dst.Close()
}

// Версия пишется после каждого шага миграции: у MySQL DDL фиксируется сам, и
// оборванная на втором шаге миграция, записывай она версию только в конце,
// на следующем старте повторила бы и первый шаг — а его выражения повтора не
// обязаны выдерживать. У PostgreSQL миграция — одна транзакция: обрыв
// откатывает её целиком, и повтор начинается с нуля (ADR-0034).
func TestMigrationRecordsEachStepAndResumesAfterFailure(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			db, err := Open(t.Context(), driver, fresh(t), Pool{})
			require.NoErrorf(t, err, "%s: база обязана открываться", driver)
			t.Cleanup(func() { _ = db.Close() })

			broken := [][]string{
				{`CREATE TABLE step_one (id INT)`},
				{`CREATE TABLE IF NOT EXISTS step_two (id INT)`, `THIS IS NOT SQL`},
			}
			require.Errorf(t, migrate(t.Context(), db, "probe", broken), "%s: шаг с ошибкой обязан ронять миграцию", driver)

			v, err := readVersion(t.Context(), db.DB, db.d, "probe")
			if driver == DriverMySQL {
				require.NoErrorf(t, err, "%s: версия выполненного шага обязана быть записана", driver)
				assert.Equalf(t, 1, v, "%s: записана версия последнего выполненного шага", driver)
			} else {
				require.Errorf(t, err, "%s: оборванная миграция откатывается целиком, версии нет (получено %d)", driver, v)
			}

			// Первый шаг повтора не выдерживает: таблица уже есть. Повторить
			// его могла бы только миграция, не записавшая версию после него.
			fixed := [][]string{
				{`CREATE TABLE step_one (id INT)`},
				{`CREATE TABLE IF NOT EXISTS step_two (id INT)`},
			}
			require.NoErrorf(t, migrate(t.Context(), db, "probe", fixed),
				"%s: повтор обязан продолжиться с записанной версии", driver)
			v, err = readVersion(t.Context(), db.DB, db.d, "probe")
			require.NoErrorf(t, err, "%s: версия обязана читаться", driver)
			assert.Equalf(t, 2, v, "%s: после повтора записана версия обоих шагов", driver)
		})
	}
}
