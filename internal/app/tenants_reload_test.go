package app

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"

	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/tenant"
)

// hangingSource — источник арендаторов, чьё чтение ждёт до отмены контекста.
// Так ведёт себя таблица под блокировкой: SELECT, вставший в очередь за
// ALTER TABLE (метаданные MySQL, ACCESS EXCLUSIVE у PostgreSQL), ждёт без
// срока — lock_wait_timeout MySQL по умолчанию год, lock_timeout PostgreSQL —
// ноль, то есть без предела.
type hangingSource struct{ loads atomic.Int32 }

func (s *hangingSource) Load(ctx context.Context) ([]tenant.Tenant, error) {
	s.loads.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

// Перезагрузка, не уложившаяся до следующей по расписанию, — отказ с записью
// и счётчиком, а не цикл, молча вставший до снятия блокировки: пока он стоял,
// правка таблицы не доходила до процесса, и ни журнал, ни метрика об этом не
// говорили (NFR-13).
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
			reloadTenants(ctx, registry, time.Minute, metrics, slog.New(slog.NewJSONHandler(out, nil)))
		}()

		// Часы пузыря — виртуальные: три периода проходят мгновенно.
		time.Sleep(3*time.Minute + time.Second)
		synctest.Wait()

		assert.Containsf(t, scrapeHandler(t, metrics), `bsetup_push_driver_errors_total{driver="tenants",op="reload"} 2`,
			"каждая перезагрузка, не уложившаяся в период, обязана считаться отказом (начато загрузок: %d)", src.loads.Load())
		assert.Truef(t, strings.Contains(out.String(), "перезагрузка арендаторов не удалась"),
			"зависшая перезагрузка обязана оставлять запись в журнале, лог: %q", out.String())

		cancel()
		<-done
	})
}
