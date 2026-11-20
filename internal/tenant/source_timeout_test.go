package tenant

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Чтение таблицы арендаторов, не получившее ответа (таблица под ALTER TABLE,
// оборванная сеть), заканчивается отказом за loadTimeout. Сроки драйверов
// единого предела не дают: у MySQL это ReadTimeout пула (не короче ioTimeout
// драйвера sqldb), у PostgreSQL lock_timeout обрывает только ожидание
// блокировки, а при обрыве сети срока чтения у pgx нет. Тем же чтением реестр
// загружается при старте и в inspect, и без общего срока процесс ждал бы до
// открытия портов без единой записи (NFR-13).
func TestSQLSourceLoadGivesUpOnHangingRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		table := &fakeTable{hang: true}
		src := NewSQLSource(table.open(t), config.Limits{}, nil)

		// Контекст вызывающего срока не имеет — как при старте и в inspect.
		// Отмена в конце теста нужна, чтобы зависшая загрузка (на коде без
		// срока) не оставила горутину и тест упал сообщением, а не взаимной
		// блокировкой пузыря.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		type result struct {
			tenants []Tenant
			err     error
		}
		done := make(chan result, 1)
		start := time.Now()
		go func() {
			tenants, err := src.Load(ctx)
			done <- result{tenants, err}
		}()

		// Часы пузыря — виртуальные: срок проходит мгновенно.
		time.Sleep(loadTimeout + time.Second)
		synctest.Wait()

		select {
		case got := <-done:
			require.ErrorIsf(t, got.err, context.DeadlineExceeded,
				"чтение, не уложившееся в срок, — отказ по сроку, а не пустой список: %v", got.err)
			assert.Nilf(t, got.tenants, "при отказе списка нет")
			assert.LessOrEqualf(t, time.Since(start), loadTimeout+time.Second,
				"отказ обязан наступить по сроку чтения")
		default:
			t.Fatalf("Load не вернулся за %s (чтений начато: %d): чтение таблицы арендаторов обязано иметь срок",
				loadTimeout+time.Second, table.reads.Load())
		}
	})
}

// Срок вызывающего, более близкий, чем loadTimeout, остаётся в силе: цикл
// перезагрузки ставит срок tenants.reload_interval, и источник
// его не удлиняет.
func TestSQLSourceLoadKeepsCallerEarlierDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		table := &fakeTable{hang: true}
		src := NewSQLSource(table.open(t), config.Limits{}, nil)

		ctx, cancel := context.WithTimeout(context.Background(), loadTimeout/5)
		defer cancel()
		start := time.Now()

		_, err := src.Load(ctx)

		require.ErrorIsf(t, err, context.DeadlineExceeded, "срок вызывающего обязан действовать: %v", err)
		assert.Equalf(t, loadTimeout/5, time.Since(start),
			"источник не удлиняет срок вызывающего до собственного")
	})
}
