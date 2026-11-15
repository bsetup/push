package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/backend/redis"
	"bsetup-push/internal/backend/sqldb"
	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/config"
	"bsetup-push/internal/push"
	"bsetup-push/internal/stats"
)

// Драйверы трёх портов глазами процесса: консьюмерский интерфейс ядра плюс то,
// что нужно лайфсайклу, а ядру нет, — сборщик мусора (ADR-0008) и закрытие.
// Интерфейсы объявлены здесь, у потребителя: сами драйверы о них не знают и
// удовлетворяют структурно (NFR-08).
// Ping входит в интерфейс каждого порта, а не проверяется приведением типа:
// драйвер, не умеющий отвечать о своей доступности, /readyz считал бы
// исправным молча (NFR-17).
type (
	store interface {
		push.Store
		CollectGarbage(ctx context.Context) (int, error)
		pinger
		io.Closer
	}

	bus interface {
		push.Bus
		pinger
		io.Closer
	}

	presence interface {
		push.Presence
		pinger
		io.Closer
	}
)

// driverDeps — всё, что драйверу нужно помимо собственной строки подключения.
// Горизонты живут в общих лимитах, а не в отдельной секции хранилища: они же
// ограничивают expiry сообщения (FR-29) и срок метки присутствия (FR-33).
type driverDeps struct {
	Limits config.Limits

	// Origin — uid процесса (ADR-0019). Нужен шине: конверт несёт его, а
	// приёмник отбрасывает совпадающие с собственным (FR-38).
	Origin string

	// Metrics — метрики процесса. Драйверу они передаются не целиком, а
	// отдельными колбэками: шине нужен один — счётчик разрывов (NFR-16).
	Metrics *stats.Metrics

	Logger *slog.Logger

	// ReadOnly — драйверы только на чтение: так их открывает inspect
	// (ADR-0041). Файл SQLite не создаётся, схема не мигрирует, а лишь
	// сверяется; присутствие sql и redis не вычищает записи процессов. Не
	// читают флаг хранилище redis — при открытии оно только спрашивает
	// политику вытеснения — и драйверы memory: в памяти inspect читать и
	// заводить нечего.
	ReadOnly bool
}

// factory — конструктор драйвера одного порта. Тип общий для трёх таблиц:
// различаются они только тем, что возвращают.
type factory[T any] func(ctx context.Context, cfg config.Driver, deps driverDeps) (T, error)

// Таблицы фабрик драйверов трёх портов (ADR-0003). Ключи обязаны совпадать со
// списками допустимых значений в config (NFR-09) — единственный источник правды
// по именам там, а не здесь; совпадение множеств целиком проверяется тестом.
var (
	storeFactories = map[string]factory[store]{
		config.DriverMemory: func(_ context.Context, _ config.Driver, deps driverDeps) (store, error) {
			return memory.NewStore(memory.StoreOptions{
				MessageTTL: deps.Limits.MessageTTL.Duration(),
				ChannelTTL: deps.Limits.ChannelTTL.Duration(),
				Logger:     deps.Logger,
			}), nil
		},
		config.DriverSQLite: func(ctx context.Context, cfg config.Driver, deps driverDeps) (store, error) {
			return sqlite.NewStore(ctx, cfg.DSN, sqlite.Options{
				MessageTTL:   deps.Limits.MessageTTL.Duration(),
				ChannelTTL:   deps.Limits.ChannelTTL.Duration(),
				OpTimeout:    cfg.OpTimeout.Duration(),
				MaxOpenConns: cfg.MaxOpenConns,
				ReadOnly:     deps.ReadOnly,
				Logger:       deps.Logger,
			})
		},
		config.DriverRedis: func(ctx context.Context, cfg config.Driver, deps driverDeps) (store, error) {
			return redis.NewStore(ctx, redis.StoreOptions{
				DSN:          cfg.DSN,
				MessageTTL:   deps.Limits.MessageTTL.Duration(),
				ChannelTTL:   deps.Limits.ChannelTTL.Duration(),
				OpTimeout:    cfg.OpTimeout.Duration(),
				MaxOpenConns: cfg.MaxOpenConns,
				Logger:       deps.Logger,
			})
		},
		// mysql и postgres — два ключа конфигурации на один пакет: диалект
		// назван прямо, а не выведен из строки подключения, поэтому адрес
		// чужой СУБД даёт отказ, а не молчаливое подключение не туда.
		config.DriverMySQL:    sqlStore(config.DriverMySQL),
		config.DriverPostgres: sqlStore(config.DriverPostgres),
	}

	busFactories = map[string]factory[bus]{
		config.DriverLocal: func(_ context.Context, _ config.Driver, _ driverDeps) (bus, error) {
			return memory.NewBus(), nil
		},
		config.DriverRedis: func(_ context.Context, cfg config.Driver, deps driverDeps) (bus, error) {
			return redis.NewBus(redis.BusOptions{
				DSN:          cfg.DSN,
				Origin:       deps.Origin,
				OpTimeout:    cfg.OpTimeout.Duration(),
				MaxOpenConns: cfg.MaxOpenConns,
				// Шов OnDisconnect заведён драйвером ровно под этот
				// счётчик: разрыв подписки виден только внутри драйвера, а
				// межинстансная доставка на нём и прекращается (NFR-16).
				OnDisconnect: func(int, time.Duration, error) { deps.Metrics.BusDisconnected() },
				Logger:       deps.Logger,
			})
		},
	}

	presenceFactories = map[string]factory[presence]{
		config.DriverMemory: func(_ context.Context, _ config.Driver, deps driverDeps) (presence, error) {
			return memory.NewPresence(memory.PresenceOptions{
				OnlineTTL:   deps.Limits.OnlineTTL.Duration(),
				OnlineDelta: deps.Limits.OnlineDelta.Duration(),
				Logger:      deps.Logger,
			}), nil
		},
		config.DriverRedis: func(_ context.Context, cfg config.Driver, deps driverDeps) (presence, error) {
			return redis.NewPresence(redis.PresenceOptions{
				DSN:          cfg.DSN,
				OnlineTTL:    deps.Limits.OnlineTTL.Duration(),
				OnlineDelta:  deps.Limits.OnlineDelta.Duration(),
				OpTimeout:    cfg.OpTimeout.Duration(),
				MaxOpenConns: cfg.MaxOpenConns,
				ReadOnly:     deps.ReadOnly,
				Logger:       deps.Logger,
			})
		},
		// У присутствия имя драйвера одно на все СУБД: диалект здесь виден из
		// строки подключения, и отдельных ключей mysql и postgres в конфиге
		// нет (docs/configuration.md §5).
		config.DriverSQL: func(ctx context.Context, cfg config.Driver, deps driverDeps) (presence, error) {
			return sqldb.NewPresence(ctx, sqldb.PresenceOptions{
				DSN:          cfg.DSN,
				OnlineTTL:    deps.Limits.OnlineTTL.Duration(),
				OnlineDelta:  deps.Limits.OnlineDelta.Duration(),
				OpTimeout:    cfg.OpTimeout.Duration(),
				MaxOpenConns: cfg.MaxOpenConns,
				ReadOnly:     deps.ReadOnly,
				Logger:       deps.Logger,
			})
		},
	}
)

// sqlStore — фабрика хранилища на SQL-СУБД названного диалекта. Обе записи
// таблицы отличаются только именем, и разводить их копией значило бы завести
// два места, где чинить одну ошибку.
func sqlStore(driver string) factory[store] {
	return func(ctx context.Context, cfg config.Driver, deps driverDeps) (store, error) {
		return sqldb.NewStore(ctx, sqldb.StoreOptions{
			Driver:       driver,
			DSN:          cfg.DSN,
			MessageTTL:   deps.Limits.MessageTTL.Duration(),
			ChannelTTL:   deps.Limits.ChannelTTL.Duration(),
			OpTimeout:    cfg.OpTimeout.Duration(),
			MaxOpenConns: cfg.MaxOpenConns,
			ReadOnly:     deps.ReadOnly,
			Logger:       deps.Logger,
		})
	}
}

// buildDrivers собирает драйверы трёх портов по таблицам фабрик и кладёт
// каждый на полку shelf: при отказе старта собранные закрываются сразу, а в
// остановке — в её сроке, до записи «остановка завершена».
func buildDrivers(
	ctx context.Context,
	cfg config.Config,
	deps driverDeps,
	shelf *shelf,
) (store, bus, presence, error) {
	st, err := build(ctx, "store", storeFactories, cfg.Store, deps)
	if err != nil {
		return nil, nil, nil, err
	}
	shelf.put("store", st.Close)

	bs, err := build(ctx, "bus", busFactories, cfg.Bus, deps)
	if err != nil {
		return nil, nil, nil, err
	}
	shelf.put("bus", bs.Close)

	pr, err := build(ctx, "presence", presenceFactories, cfg.Presence, deps)
	if err != nil {
		return nil, nil, nil, err
	}
	shelf.put("presence", pr.Close)
	return st, bs, pr, nil
}

// build выбирает драйвер по имени из конфигурации. Имя, прошедшее валидацию,
// но не имеющее реализации, — это отказ при старте, а не молчаливая работа без
// порта: такая конфигурация неработоспособна, и узнать об этом эксплуатант
// обязан сразу, а не по отсутствию доставки. Совпадение таблиц фабрик с
// именами валидатора держит TestFactoryTablesMatchConfigDriverNames (NFR-09).
func build[T any](
	ctx context.Context,
	port string,
	table map[string]factory[T],
	cfg config.Driver,
	deps driverDeps,
) (T, error) {
	var zero T
	f, ok := table[cfg.Name]
	if !ok {
		return zero, fmt.Errorf("драйвер %s = %q ещё не реализован", port, cfg.Name)
	}
	drv, err := f(ctx, cfg, deps)
	if err != nil {
		return zero, fmt.Errorf("драйвер %s = %q: %w", port, cfg.Name, err)
	}
	return drv, nil
}
