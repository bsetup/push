package sqldb

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"

	"bsetup-push/internal/backend/sqlite"
)

// Старт драйвера при недоступной СУБД (ADR-0035). Работы старта — проверка
// связи и миграция схемы — исполняются при первой удачной связи, а не только
// при сборке драйвера: недоступная при старте СУБД старт процесса не
// останавливает, процесс поднимает слушатели, а /readyz отвечает 503, пока
// недоступно хранилище (ADR-0027). Отказ при старте — только за
// неработоспособную конфигурацию: СУБД ответила, и ответ не изменится сам —
// схема новее программы, пустая схема без прав на DDL. Такой же ответ,
// полученный позже, делает порт неработоспособным до перезапуска.

// errPreparing — подготовка уже идёт в другой операции: ждать её здесь
// незачем, операция отказывает сразу, как отказала бы и на недоступной СУБД.
var errPreparing = errors.New("связь с СУБД устанавливается")

// refusal — отказ, который не исчезнет сам: работать с этой базой нельзя.
type refusal struct{ err error }

func (r *refusal) Error() string { return r.err.Error() }
func (r *refusal) Unwrap() error { return r.err }

// isRefusal отвечает, неработоспособна ли конфигурация.
func isRefusal(err error) bool {
	var r *refusal
	return errors.As(err, &r)
}

// gate — подготовка драйвера к работе, исполняемая один раз при первой
// удачной связи.
type gate struct {
	mu      sync.Mutex
	ready   atomic.Bool
	refused error
	prepare func(ctx context.Context) error
}

// pass пропускает операцию, если драйвер готов, иначе пытается подготовить
// его. Отказ конфигурации запоминается: следующие операции получают его же,
// не спрашивая СУБД снова.
func (g *gate) pass(ctx context.Context) error {
	if g.ready.Load() {
		return nil
	}
	if !g.mu.TryLock() {
		return errPreparing
	}
	defer g.mu.Unlock()
	if g.ready.Load() {
		return nil
	}
	if g.refused != nil {
		return g.refused
	}
	err := g.prepare(ctx)
	switch {
	case err == nil:
		g.ready.Store(true)
	case isRefusal(err):
		g.refused = err
	}
	return err
}

// start — подготовка при сборке драйвера. Отказ конфигурации — ошибка сборки;
// недоступность — запись в лог, и драйвер собирается: работы старта
// дождутся первой удачной связи.
func (g *gate) start(ctx context.Context, port string, log *slog.Logger) error {
	err := g.pass(ctx)
	if err == nil || isRefusal(err) {
		return err
	}
	log.Error(port+" недоступно при старте: процесс запускается, работы старта (проверка связи, миграция схемы) "+
		"пройдут при первой удачной связи", slog.String("port", port), slog.Any("error", err))
	return nil
}

// prepareDB — работы старта на сетевой СУБД: связь, затем схема компонента;
// у подключения на чтение схема не мигрирует, а только сверяется (ADR-0041).
// Отказ связи — недоступность; отказ миграции — неработоспособная
// конфигурация, если это права или схема новее программы, и недоступность в
// остальных случаях (обрыв, срок ожидания блокировки миграции). У файла SQLite
// недоступности не бывает: любой отказ — конфигурация, в том числе не снятая
// перед миграцией копия файла; о снятой пишется в log (ADR-0072).
func prepareDB(db *DB, component string, steps [][]string, log *slog.Logger) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		pingCtx, cancel := db.op(ctx)
		err := db.PingContext(pingCtx)
		cancel()
		if err != nil {
			err = fmt.Errorf("sqldb: база недоступна (%s): %w", db.d.name, err)
			if db.d.name == DriverSQLite {
				return &refusal{err}
			}
			return err
		}
		if db.pool.ReadOnly {
			// Связь есть, и ответ о схеме сам не изменится, пока не
			// стартует serve: любой отказ сверки — отказ конфигурации.
			if err = checkVersion(ctx, db, component, steps); err != nil {
				return &refusal{err}
			}
			return nil
		}
		err = migrate(ctx, db, component, steps, log)
		if err != nil && (db.d.name == DriverSQLite || db.d.denied(err) || errors.Is(err, sqlite.ErrSchemaNewer)) {
			return &refusal{err}
		}
		return err
	}
}
