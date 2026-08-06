package app

import (
	"context"
	"io"
	"log/slog"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/config"
	"bsetup-push/internal/push"
)

// store — драйвер порта Store глазами процесса: консьюмерский интерфейс ядра
// плюс то, что нужно лайфсайклу, а ядру нет, — сборщик мусора (ADR-0008) и
// закрытие. Интерфейс объявлен здесь, у потребителя: сами драйверы о нём не
// знают и удовлетворяют ему структурно (NFR-08).
type store interface {
	push.Store
	CollectGarbage(ctx context.Context) (int, error)
	io.Closer
}

// storeDeps — всё, что драйверу Store нужно помимо собственной строки
// подключения. Горизонты живут в общих лимитах, а не в отдельной секции
// хранилища: они же ограничивают expiry сообщения (FR-29).
type storeDeps struct {
	Limits config.Limits
	Logger *slog.Logger
}

type storeFactory func(ctx context.Context, cfg config.Driver, deps storeDeps) (store, error)

// driverFactory — конструктор драйвера портов Bus и Presence. Подпись
// уточнится в шаге 5 вместе с их интерфейсами в internal/push; до тех пор тип
// фиксирует только форму таблицы: имя драйвера из config → конструктор.
type driverFactory func(config.Driver) (any, error)

// Таблицы фабрик драйверов трёх портов (ADR-0003). Ключи обязаны быть
// подмножеством списков допустимых значений в config (NFR-09) — единственный
// источник правды по именам там, а не здесь. Полный набор — к шагу 11.
var (
	storeFactories = map[string]storeFactory{
		config.DriverMemory: func(_ context.Context, _ config.Driver, deps storeDeps) (store, error) {
			return memory.NewStore(memory.Options{
				MessageTTL: deps.Limits.MessageTTL.Duration(),
				ChannelTTL: deps.Limits.ChannelTTL.Duration(),
				Logger:     deps.Logger,
			}), nil
		},
		config.DriverSQLite: func(ctx context.Context, cfg config.Driver, deps storeDeps) (store, error) {
			return sqlite.NewStore(ctx, cfg.DSN, sqlite.Options{
				MessageTTL: deps.Limits.MessageTTL.Duration(),
				ChannelTTL: deps.Limits.ChannelTTL.Duration(),
				Logger:     deps.Logger,
			})
		},
	}
	busFactories      = map[string]driverFactory{}
	presenceFactories = map[string]driverFactory{}
)
