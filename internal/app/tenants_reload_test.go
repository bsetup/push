package app

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/tenant"
)

// hangingSource — источник арендаторов, чьё чтение ждёт до отмены контекста.
// Так ведёт себя таблица, не отвечающая на запрос: SELECT за ALTER TABLE
// (метаданные MySQL) или после обрыва сети. Сроки драйверов этого не
// ограничивают единым пределом: ReadTimeout пула MySQL — наибольший из
// sqldb.ioTimeout и срока операции, а у PostgreSQL срока чтения у pgx нет
// (lock_timeout обрывает только ожидание блокировки).
type hangingSource struct{ loads atomic.Int32 }

func (s *hangingSource) Load(ctx context.Context) ([]tenant.Tenant, error) {
	s.loads.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

// Перезагрузка, не уложившаяся до следующей по расписанию, — отказ с записью
// и счётчиком, а не цикл, молча вставший до снятия блокировки: пока он стоит,
// правка таблицы до процесса не доходит (NFR-13).
func TestTenantReloadHangingPastIntervalIsCountedAsFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &hangingSource{}
		registry := tenant.NewRegistry(tenant.DefaultFromConfig(config.Config{}), src)
		metrics := stats.NewMetrics()
		out := &syncBuffer{}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			r := &reloader{
				registry: registry,
				interval: time.Minute,
				metrics:  metrics,
				log:      slog.New(slog.NewJSONHandler(out, nil)),
			}
			r.run(ctx, nil, nil)
		}()

		// Часы пузыря — виртуальные: три периода проходят мгновенно.
		time.Sleep(3*time.Minute + time.Second)
		synctest.Wait()

		assert.Containsf(t, scrapeHandler(t, metrics), `bsetup_push_driver_errors_total{driver="tenants",op="reload"} 2`,
			"каждая перезагрузка, не уложившаяся в период, обязана считаться отказом (начато загрузок: %d)", src.loads.Load())
		assert.Containsf(t, out.String(), "перезагрузка арендаторов не удалась",
			"зависшая перезагрузка обязана оставлять запись в журнале, лог: %q", out.String())

		cancel()
		<-done
	})
}

// Арендаторы только явные (ADR-0067): пустая таблица арендаторов при
// tenants.source = "sql" — отказ при старте, а не процесс, отвечающий 4036 на
// каждый запрос. Таблица, опустевшая на работающем процессе, действующий
// снимок не трогает: перечитывание отказывает с записью в журнале, а
// известные арендаторы обслуживаются дальше, и удалённая по ошибке строка не
// отключает порталы до следующей правки.
//
// Период перечитывания — секунда: он же срок одной перезагрузки
// (reloadWithin), и под -race чтение таблицы не укладывается в короткий
// период, так что вместо отказа пустой таблицы шли бы отказы по сроку.
func TestEmptySQLTenantTableRefusesStartAndKeepsSnapshotOnReload(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "tenants.db")
	db := openTenantsFile(t, dsn)

	err := runWithin(t, tenantsRunConfig(t, config.TenantSourceSQL, dsn, "1s"))

	require.Errorf(t, err, "пустая таблица арендаторов обязана валить старт")
	assert.Containsf(t, err.Error(), "ни один источник не дал арендатора", "отказ называет причину: %v", err)

	insertTenantRow(t, db, "portal-a", "client-a")
	insertTenantRow(t, db, "portal-b", "client-b")
	out := &syncBuffer{}
	done, cancel := startRun(tenantsRunConfig(t, config.TenantSourceSQL, dsn, "1s"), nil, out)
	defer cancel()
	waitStarted(t, out)
	address := listenerAddress(t, out)
	require.Equalf(t, http.StatusOK, publishAs(t, address, "client-a"), "арендатор из таблицы обслуживается")

	_, err = db.ExecContext(t.Context(), `DELETE FROM tenants`)
	require.NoErrorf(t, err, "таблица арендаторов очищается")

	require.Eventuallyf(t, func() bool {
		return strings.Contains(out.String(), "ни один источник не дал арендатора")
	}, 10*time.Second, 20*time.Millisecond,
		"перечитывание опустевшей таблицы обязано отказывать с записью в журнале, лог: %q", out.String())
	assert.Equalf(t, http.StatusOK, publishAs(t, address, "client-a"),
		"после отказа перечитывания арендатор прежнего снимка обслуживается")

	cancel()
	require.NoErrorf(t, waitDone(t, done), "остановка процесса обязана завершаться без ошибки")
}
