package redis

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/push"
)

const (
	// defaultReconnectDelay — пауза перед первой попыткой переподключения,
	// defaultReconnectMaxDelay — её потолок
	// (site/content/docs/architecture/failures.md §9). Пауза растёт экспонентой,
	// чтобы сервер Redis, долго лежавший, не получил шторм
	// подключений от всех процессов сразу.
	defaultReconnectDelay    = 500 * time.Millisecond
	defaultReconnectMaxDelay = 30 * time.Second

	// defaultReadIdle — сколько ждать новой записи потока одним блокирующим
	// чтением. Тишина в потоке — норма, а не признак беды: по её сроку процесс
	// ставит якорь (bus_stream.go), и позиция читателя остаётся свежей, сколько
	// бы ни длился простой. Ответа на чтение дольше срока и запаса — меньшего
	// из op_timeout и 10 с (tail.wait) — процесс не ждёт: так замечается
	// исчезнувшая сеть без FIN, которую иначе нашли бы таймауты TCP, то есть
	// через минуты.
	defaultReadIdle = 30 * time.Second

	// defaultRetention — срок хранения записей потока: записи старше обрезает
	// следующая запись процесса (ADR-0080). Разрыв дольше срока дочитать уже
	// нельзя — после него Resync.
	defaultRetention = 5 * time.Minute

	// defaultReplayEnvelopes и defaultReplayBytes — потолок пачки Resumed, как
	// у очереди отправителя в шину (ADR-0080, решение (е)): пачка больше —
	// Resync, а не память без предела.
	defaultReplayEnvelopes = 10000
	defaultReplayBytes     = 64 << 20

	// readCount — записей за одно чтение потока: большие пачки дочитываются
	// страницами, и ответ Redis на одно чтение ограничен.
	readCount = 100

	// streamBuffer — запас потока конвертов. Приёмник в ядре разбирает поток
	// быстро (hub.Broadcast не ждёт сокетов), но запас позволяет пережить
	// всплеск, не задерживая чтение потока Redis.
	streamBuffer = 256
)

// BusOptions — параметры драйвера шины. Собираются в DI-корне (internal/app).
type BusOptions struct {
	DSN string

	// Origin — uid этого процесса (ADR-0019). По нему приёмник отбрасывает
	// собственные публикации, вернувшиеся с шины (FR-38).
	Origin string

	// KeyPrefix — пространство имён ключа потока шины.
	KeyPrefix string

	// OpTimeout — bus.op_timeout, срок одной публикации, якоря и страницы
	// чтения; MaxOpenConns — bus.max_open_conns, размер пула соединений
	// публикации (у чтения своё соединение сверх него). Ноль — умолчание.
	OpTimeout    time.Duration
	MaxOpenConns int

	// ReconnectDelay и ReconnectMaxDelay — стартовая пауза переподключения и её
	// потолок; пауза удваивается на каждой неудачной попытке подряд и
	// сбрасывается на успешной.
	ReconnectDelay    time.Duration
	ReconnectMaxDelay time.Duration

	// ReadIdle — срок одного блокирующего чтения потока; по нему процесс
	// ставит якорь.
	ReadIdle time.Duration

	// Retention — срок хранения записей потока; ноль — умолчание.
	Retention time.Duration

	// ReplayEnvelopes и ReplayBytes — потолок пачки пропущенного за разрыв;
	// ноль — умолчание.
	ReplayEnvelopes int
	ReplayBytes     int

	// OnDisconnect — шов для метрики разрыва шины (NFR-16,
	// bsetup_push_bus_disconnect_total): через него внешний код видит и число
	// разрывов, и растущую паузу между попытками. Вызывается перед паузой, из
	// горутины приёма.
	OnDisconnect func(attempt int, delay time.Duration, err error)

	Logger *slog.Logger
}

// Bus — межинстансная доставка через поток Redis (FR-37, ADR-0080): один
// поток на установку, публикация — запись в него, приём — чтение от своей
// позиции. Локальную доставку шина не выполняет: своим соединениям сообщение
// уже разослал hub.
type Bus struct {
	client goredis.UniversalClient
	dsn    string
	pool   pool
	stream string
	origin string

	retention time.Duration
	replay    replayLimit
	delay     time.Duration
	maxDelay  time.Duration
	readIdle  time.Duration

	// last — миллисекунды ID последней записи, которую процесс добавил в
	// поток: часы Redis для порога обрезки (trimBelow). Ноль — ещё не писал.
	last atomic.Int64

	// anchors — номер последнего якоря процесса (anchorValue).
	anchors atomic.Uint64

	// policy спрашивает политику вытеснения на каждом новом соединении обоих
	// клиентов шины (bus_policy.go).
	policy policyCheck

	onDisconnect func(attempt int, delay time.Duration, err error)
	log          *slog.Logger
}

func NewBus(o BusOptions) (*Bus, error) {
	pl := newPool(o.OpTimeout, o.MaxOpenConns)
	b := &Bus{
		dsn:          o.DSN,
		pool:         pl,
		stream:       busStream(prefixOr(o.KeyPrefix)),
		origin:       o.Origin,
		retention:    o.Retention,
		replay:       replayLimit{o.ReplayEnvelopes, o.ReplayBytes},
		delay:        o.ReconnectDelay,
		maxDelay:     o.ReconnectMaxDelay,
		readIdle:     o.ReadIdle,
		onDisconnect: o.OnDisconnect,
		log:          o.Logger,
	}
	// Нулевое значение означает «не задано»: пауза в ноль превратила бы
	// переподключение в busy-loop, нулевой срок чтения — в непрерывные якоря,
	// а нулевой срок хранения обрезал бы поток раньше, чем его прочтут.
	if b.delay <= 0 {
		b.delay = defaultReconnectDelay
	}
	if b.maxDelay < b.delay {
		b.maxDelay = max(defaultReconnectMaxDelay, b.delay)
	}
	if b.readIdle <= 0 {
		b.readIdle = defaultReadIdle
	}
	if b.retention <= 0 {
		b.retention = defaultRetention
	}
	if b.replay.envelopes <= 0 {
		b.replay.envelopes = defaultReplayEnvelopes
	}
	if b.replay.bytes <= 0 {
		b.replay.bytes = defaultReplayBytes
	}
	if b.log == nil {
		b.log = slog.Default()
	}
	b.policy.react = b.notePolicy
	client, err := newClient(o.DSN, pl, &b.policy)
	if err != nil {
		return nil, err
	}
	b.client = client
	return b, nil
}

// busStream — ключ потока шины. Хеш-тег {bus} кладёт его в один слот Redis
// Cluster. Поток — ключ, поэтому номер базы из DSN разделяет шину, как и
// прочие ключи (см. defaultKeyPrefix).
func busStream(prefix string) string { return prefix + ":{bus}" }

// Close закрывает клиента публикации. Горутину чтения и её клиента
// останавливает контекст Subscribe, а не закрытие: порядок остановки процесса
// задаёт internal/app.
func (b *Bus) Close() error { return b.client.Close() }

// Ping отвечает на вопрос /readyz о доступности порта. Спрашивается то же
// соединение, которым идёт публикация, а не чтение: у него своё, и его разрыв
// виден счётчиком bsetup_push_bus_disconnect_total.
func (b *Bus) Ping(ctx context.Context) error {
	ctx, cancel := b.pool.op(ctx)
	defer cancel()
	return b.client.Ping(ctx).Err()
}

// Publish отправляет конверты остальным инстансам одной операцией, не дольше
// bus.op_timeout (ADR-0053): по записи XADD на конверт, конвейером go-redis.
// Команды пишутся одним соединением подряд, Redis исполняет их в порядке
// прихода, и записи встают в поток в порядке аргументов. Круг до сервера один
// на пачку, а не на конверт. Каждая запись обрезает поток по сроку хранения
// (trimBelow). Конверт, который не кодируется, отказывает всей пачке до
// отправки: на проводе её не будет, а отказ несёт push.ErrUnsendable — повтор
// его не исправит, и ядро пачку не повторяет (ADR-0080).
func (b *Bus) Publish(ctx context.Context, envs ...push.Envelope) error {
	raws := make([][]byte, 0, len(envs))
	for _, env := range envs {
		raw, err := encodeEnvelope(env)
		if err != nil {
			return fmt.Errorf("%w: %w", push.ErrUnsendable, err)
		}
		raws = append(raws, raw)
	}
	if len(raws) == 0 {
		return nil
	}
	ctx, cancel := b.pool.op(ctx)
	defer cancel()
	below := trimBelow(b.last.Load(), b.retention)
	cmds, err := b.client.Pipelined(ctx, func(p goredis.Pipeliner) error {
		for _, raw := range raws {
			p.XAdd(ctx, b.entry(below, map[string]any{fieldEnvelope: raw}))
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("публикация %d конвертов на шину: %w", len(raws), err)
	}
	if last, ok := cmds[len(cmds)-1].(*goredis.StringCmd); ok {
		b.advance(last.Val())
	}
	return nil
}

// Subscribe открывает поток конвертов, опубликованных другими инстансами.
// Чтение идёт своим клиентом на одно соединение: блокирующее чтение go-redis
// отмены контекста не слышит, и остановить его можно, только закрыв клиента.
//
// Подписка — якорь процесса в потоке: его ID становится позицией, и
// публикация, отправленная сразу за Subscribe, встанет в поток после неё.
// История до якоря не повторяется. Якорь ставится синхронно, в сроке операции
// шины; неудача подписку не отменяет — поток остаётся живым, а цикл приёма
// переподключается сам (site/content/docs/architecture/failures.md §9) и,
// позиции не имея, ставит Resync.
func (b *Bus) Subscribe(ctx context.Context) (<-chan push.Envelope, error) {
	reader, err := b.newReader()
	if err != nil {
		return nil, err
	}
	src := &tail{b: b, c: reader}
	stream := make(chan push.Envelope, streamBuffer)
	pos, err := src.anchor(ctx)
	if err != nil {
		b.log.Error("подписка на шину не установлена", slog.Any("error", err))
	}
	go func() {
		// Клиента чтения закрывает отмена контекста: блокирующее чтение
		// иначе дождалось бы своего срока, и остановка процесса ждала бы его
		// вместе с ним.
		stop := context.AfterFunc(ctx, func() { _ = reader.Close() })
		defer func() {
			if stop() {
				_ = reader.Close()
			}
		}()
		b.run(ctx, src, pos, err, stream)
	}()
	return stream, nil
}

// newReader — клиент чтения подписки: одно соединение (у Redis Cluster — на
// узел, а поток читается с мастера слота {bus}), и политику вытеснения
// оно спрашивает, как и соединения публикации (bus_policy.go).
func (b *Bus) newReader() (goredis.UniversalClient, error) {
	return newClient(b.dsn, newPool(b.pool.opTimeout, 1), &b.policy)
}
