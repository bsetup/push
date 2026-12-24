// Package memory — драйверы портов поверх памяти процесса: Store, Presence и
// локальная шина (драйвер local). Presence и local — драйверы пресета
// standalone (site/content/docs/architecture/state.md §3.1), Store у него — sqlite. Данные не
// переживают перезапуск; взамен драйверам не нужны внешние сервисы.
//
// Store здесь предназначен для разработки и тестов. Кроме потери истории на
// перезапуске, он не возвращает память пика: карты Go не сжимаются, и после
// сборки мусора, удалившей почти всё, процесс держит основную часть пиковой
// кучи. Удержание ограничено пиком и дальше не растёт: новые записи занимают
// те же корзины. Сборщик мусора обходит историю всех арендаторов одним
// проходом под замком хранилища, и публикации с докачкой ждут его. Для
// работы подходят sqlite и сетевые хранилища.
package memory

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

const (
	// maxPerKey и maxTotal — пределы докачки на ключ индекса и суммарно
	// (FR-30, контракт push.Store.Since). Оригинал зашил их в код, и у нас они не
	// настраиваются. Каждый драйвер объявляет их у себя, совпадение держит
	// общий контрактный набор (NFR-10).
	maxPerKey = 100
	maxTotal  = 200

	// defaultTTL — умолчание обоих горизонтов (FR-33). Нулевое значение в
	// StoreOptions означает «не задано»: горизонт в ноль секунд протухал бы
	// всё сразу, и такая опечатка в конфиге стоила бы истории целиком.
	defaultTTL = 24 * time.Hour
)

// StoreOptions — параметры драйвера Store. Now подменяет часы хранилища: mid
// берёт секунды у этих часов (ADR-0002), и протухание вместе с защитой от
// перевода часов назад проверяется только управляемыми часами.
type StoreOptions struct {
	MessageTTL time.Duration
	ChannelTTL time.Duration
	Now        func() time.Time
	Logger     *slog.Logger
}

// Store — история сообщений в памяти процесса. Один мьютекс на всё хранилище:
// драйвер рассчитан на разработку и тесты, где конкуренция мала, а
// шардирование стоило бы сложности без выигрыша.
type Store struct {
	now        func() time.Time
	messageTTL time.Duration
	channelTTL time.Duration
	// messageTTLSeconds — тот же потолок в единицах поля expiry сообщения:
	// клампинг сравнивает uint32 с uint32 и не переводит длительности на
	// каждой публикации.
	messageTTLSeconds uint32
	log               *slog.Logger

	mu      sync.Mutex
	tenants map[string]*tenantData
}

// tenantData — всё состояние одного арендатора. Изоляция по tenant_id (FR-43)
// здесь буквальная: чужие данные лежат в другом объекте, и запрос до них не
// дотягивается даже при ошибке в ключе.
type tenantData struct {
	// lastSec — последняя выданная секунда: по ней second не даёт mid уйти
	// назад при переводе часов (FR-32, ADR-0002).
	lastSec int64
	counter uint64
	msgs    map[protocol.MessageID]stored
	index   map[indexKey][]protocol.MessageID
}

// indexKey — ключ индекса канала. Приватное и публичное пространства
// независимы: один и тот же channel.ID даёт в них разные ключи (push.Store).
type indexKey struct {
	public bool
	id     channel.ID
}

// stored — сообщение в том виде, в каком оно уходит на провод: закодированный
// protobuf, как и в оригинале. Готовый блоб отвязывает историю от того, что
// вызывающий код сделает с сообщением после Commit.
type stored struct {
	body      []byte
	expiresAt time.Time
}

func NewStore(o StoreOptions) *Store {
	s := &Store{
		now:        o.Now,
		messageTTL: o.MessageTTL,
		channelTTL: o.ChannelTTL,
		log:        o.Logger,
		tenants:    map[string]*tenantData{},
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.messageTTL <= 0 {
		s.messageTTL = defaultTTL
	}
	if s.channelTTL <= 0 {
		s.channelTTL = defaultTTL
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	s.messageTTLSeconds = ttlSeconds(s.messageTTL)
	return s
}

// Close существует ради единообразия драйверов: лайфсайкл процесса закрывает
// хранилище, не зная, есть ли за ним файл или соединение.
func (s *Store) Close() error { return nil }

// Ping отвечает на вопрос /readyz о доступности порта. У хранилища в памяти
// недоступного состояния не бывает: за ним нет ни сети, ни файла.
func (s *Store) Ping(context.Context) error { return nil }

// tenantLocked отдаёт состояние арендатора, заводя его при первом обращении.
// Вызывается только под mu.
func (s *Store) tenantLocked(tenant string) *tenantData {
	td := s.tenants[tenant]
	if td == nil {
		td = &tenantData{
			msgs:  map[protocol.MessageID]stored{},
			index: map[indexKey][]protocol.MessageID{},
		}
		s.tenants[tenant] = td
	}
	return td
}
