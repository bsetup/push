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

type hangingSource struct{ loads atomic.Int32 }

func (s *hangingSource) Load(ctx context.Context) ([]tenant.Tenant, error) {
	s.loads.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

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

// Слишком короткий интервал под -race превращает проверку пустой таблицы в таймаут.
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
