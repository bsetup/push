package redis

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

const (
	// maxPerKey и maxTotal — пределы докачки на ключ индекса и суммарно (FR-30,
	// контракт push.Store.Since). Каждый драйвер объявляет их у себя,
	// совпадение держит общий контрактный набор (NFR-10).
	maxPerKey = 100
	maxTotal  = 200

	// defaultStoreTTL — умолчание обоих горизонтов (FR-33). Ноль в
	// StoreOptions означает «не задано», как у memory.defaultTTL: горизонт в
	// ноль секунд протухал бы всё сразу.
	defaultStoreTTL = 24 * time.Hour

	// serverClock — значение аргумента скрипта выдачи mid, означающее «секунду
	// возьми у сервера». Часы вызывающего процесса для этого не годятся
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
	// временем нужно управлять: в контрактном наборе.
	Now func() time.Time

	Logger *slog.Logger
}

// Store — история сообщений в Redis: общее состояние кластера, а не одного
// процесса (site/content/docs/architecture/state.md §3). Раскладка ключей своя: совместимость по
// хранилищу с оригиналом не поддерживается (ADR-0001).
//
// Жив ли ключ, решают часы драйвера по сроку, записанному рядом со значением,
// а TTL самого ключа — уборщик: он убирает то, до чего не дошёл сборщик
// мусора (ADR-0025). Порядок тот же, что у меток присутствия: правило одно на
// все драйверы порта, в том числе на sqldb, где TTL ключа нет.
type Store struct {
	client goredis.UniversalClient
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

	log *slog.Logger

	// policy спрашивает политику вытеснения на каждом новом соединении
	// (policy.go); refused — её отказ, запомненный до перезапуска
	// (store_check.go).
	policy  policyCheck
	refused atomic.Pointer[error]

	// commit — скрипт партии (store_commit_script.go). Поле, а не переменная
	// пакета: тест подменяет его копией с обрывом посередине.
	commit *goredis.Script

	// gcPause — шов теста: зовётся между выборкой индексов каналов без
	// активности и их удалением, с ключами выборки.
	gcPause func(keys []string)

	// written — когда этот процесс последний раз писал партию арендатору:
	// список арендаторов сборщика мусора (store_tenants.go).
	writtenMu sync.Mutex
	written   map[string]time.Time
}

// NewStore собирает хранилище и пробует связь: её соединение спросит
// политику вытеснения (store_check.go). Политика allkeys-* — отказ;
// недоступный Redis — нет: проверка пройдёт при первой удачной связи
// (ADR-0035).
func NewStore(ctx context.Context, o StoreOptions) (*Store, error) {
	p := newPool(o.OpTimeout, o.MaxOpenConns)
	s := &Store{
		pool:       p,
		prefix:     prefixOr(o.KeyPrefix),
		messageTTL: o.MessageTTL,
		channelTTL: o.ChannelTTL,
		now:        o.Now,
		midSecond:  func() int64 { return serverClock },
		log:        o.Logger,
		commit:     newCommitScript(),
		written:    map[string]time.Time{},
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
	s.policy.react, s.policy.replica = s.notePolicy, s.noteReplicaPolicy
	client, err := newClient(o.DSN, p, &s.policy)
	if err != nil {
		return nil, err
	}
	s.client = client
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
