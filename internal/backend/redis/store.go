package redis

import (
	"context"
	"log/slog"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

const (
	// maxPerKey и maxTotal — пределы докачки (FR-30): не более ста сообщений
	// на ключ индекса и не более двухсот суммарно. В оригинале оба зашиты в
	// код, и у нас они тоже не настраиваются. Числа принадлежат контракту
	// порта, а не драйверу: каждая реализация объявляет их у себя, а
	// совпадение держит общий контрактный набор тестов (NFR-10).
	maxPerKey = 100
	maxTotal  = 200

	// defaultStoreTTL — умолчание обоих горизонтов (FR-33). Нулевое значение в
	// опциях означает «не задано»: горизонт в ноль секунд протухал бы всё
	// сразу.
	defaultStoreTTL = 24 * time.Hour

	// serverClock — значение аргумента скрипта выдачи mid, означающее «секунду
	// возьми у сервера». Часы вызывающего инстанса для этого не годятся
	// (ADR-0002), и подменяются они только контрактным набором.
	serverClock = -1
)

// StoreOptions — параметры драйвера истории сообщений. Собираются в DI-корне
// (internal/app).
type StoreOptions struct {
	DSN       string
	KeyPrefix string

	MessageTTL time.Duration
	ChannelTTL time.Duration

	// OpTimeout и MaxOpenConns — store.op_timeout и store.max_open_conns:
	// срок одной операции и размер пула соединений. Ноль — умолчание.
	OpTimeout    time.Duration
	MaxOpenConns int

	// Now подменяет часы хранилища. В бою поле пусто: секунду для mid выдаёт
	// сам Redis внутри атомарной операции (ADR-0002), а протухание и горизонты
	// сборщика мусора считаются по часам процесса. Задаётся только там, где
	// временем нужно управлять, — в контрактном наборе.
	Now func() time.Time

	Logger *slog.Logger
}

// Store — история сообщений в Redis: общее состояние кластера, а не одного
// процесса (docs/architecture.md §3). Раскладка ключей своя, а не перенесённая
// из оригинала: совместимость по хранилищу сознательно не поддерживается
// (ADR-0001).
//
// Жив ли ключ, решают часы драйвера по сроку, записанному рядом со значением,
// а TTL самого ключа — уборщик: он убирает то, до чего не дошёл сборщик
// мусора. Тот же порядок, что у меток присутствия, и по той же причине —
// правило одно на все драйверы порта, включая те, у которых собственного TTL
// нет вовсе (sqldb).
type Store struct {
	client *goredis.Client
	pool   pool
	prefix string

	messageTTL time.Duration
	channelTTL time.Duration
	// messageTTLSeconds — тот же потолок в единицах поля expiry сообщения:
	// клампинг сравнивает uint32 с uint32 и не переводит длительности на
	// каждой публикации.
	messageTTLSeconds uint32

	now func() time.Time
	// midSecond — секунда для выдачи mid или serverClock, если часы не
	// подменены. Отдельно от now потому, что источники у них разные: порядок
	// mid обязан быть общим для кластера, а протухание считается локально.
	midSecond func() int64

	log  *slog.Logger
	gate gate

	// commit — скрипт партии (store_commit_script.go). Поле, а не переменная
	// пакета, — ради теста, подменяющего его копией с обрывом посередине.
	commit *goredis.Script

	// gcPause — шов теста: зовётся между выборкой индексов каналов без
	// активности и их удалением, с ключами выборки.
	gcPause func(keys []string)
}

// NewStore собирает хранилище и готовит его к работе: связь и политика
// вытеснения (store_check.go). Политика allkeys-* — отказ; недоступный Redis —
// нет: подготовка пройдёт при первой удачной связи (ADR-0035).
func NewStore(ctx context.Context, o StoreOptions) (*Store, error) {
	p := newPool(o.OpTimeout, o.MaxOpenConns)
	client, err := newClient(o.DSN, p)
	if err != nil {
		return nil, err
	}

	s := &Store{
		client:     client,
		pool:       p,
		prefix:     prefixOr(o.KeyPrefix),
		messageTTL: o.MessageTTL,
		channelTTL: o.ChannelTTL,
		now:        o.Now,
		midSecond:  func() int64 { return serverClock },
		log:        o.Logger,
		commit:     newCommitScript(),
	}
	if o.Now != nil {
		s.midSecond = func() int64 { return o.Now().Unix() }
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.messageTTL <= 0 {
		s.messageTTL = defaultStoreTTL
	}
	if s.channelTTL <= 0 {
		s.channelTTL = defaultStoreTTL
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	s.messageTTLSeconds = ttlSeconds(s.messageTTL)
	if err := s.start(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	return s, nil
}

// Close существует ради единообразия драйверов: лайфсайкл процесса закрывает
// хранилище, не зная, есть ли за ним соединение.
func (s *Store) Close() error { return s.client.Close() }

// Ping отвечает на вопрос /readyz о доступности порта.
func (s *Store) Ping(ctx context.Context) error {
	ctx, cancel, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	return s.client.Ping(ctx).Err()
}
