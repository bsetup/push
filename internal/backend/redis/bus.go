package redis

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/push"
)

const (
	// defaultReconnectDelay — пауза перед первой попыткой переподключения,
	// defaultReconnectMaxDelay — её потолок (docs/architecture.md §9). Пауза
	// растёт экспонентой, чтобы сервер Redis, долго лежавший, не получил шторм
	// подключений от всех процессов сразу.
	defaultReconnectDelay    = 500 * time.Millisecond
	defaultReconnectMaxDelay = 30 * time.Second

	// defaultReadIdle — сколько ждать сообщения, прежде чем проверить связь
	// пингом. Тишина в канале pub/sub — норма, а не признак беды, поэтому
	// отличить живую подписку от исчезнувшей сети без FIN может только пинг:
	// иначе разрыв обнаружился бы по таймаутам TCP, то есть через минуты.
	defaultReadIdle = 30 * time.Second

	// streamBuffer — запас потока конвертов. Приёмник в ядре разбирает поток
	// быстро (hub.Broadcast не ждёт сокетов), но запас позволяет пережить
	// всплеск, не задерживая чтение из сокета Redis: подписчик, не успевающий
	// читать, отключается самим Redis по client-output-buffer-limit.
	streamBuffer = 256
)

// BusOptions — параметры драйвера шины. Собираются в DI-корне (internal/app).
type BusOptions struct {
	DSN string

	// Origin — uid этого процесса (ADR-0019). По нему приёмник отбрасывает
	// собственные публикации, вернувшиеся с шины (FR-38).
	Origin string

	// KeyPrefix — пространство имён канала pub/sub.
	KeyPrefix string

	// OpTimeout — bus.op_timeout, срок одной публикации; MaxOpenConns —
	// bus.max_open_conns, размер пула соединений публикации. Ноль — умолчание.
	OpTimeout    time.Duration
	MaxOpenConns int

	// ReconnectDelay и ReconnectMaxDelay — стартовая пауза переподключения и её
	// потолок; пауза удваивается на каждой неудачной попытке подряд и
	// сбрасывается на успешной.
	ReconnectDelay    time.Duration
	ReconnectMaxDelay time.Duration

	// ReadIdle — срок тишины, после которого связь проверяется пингом.
	ReadIdle time.Duration

	// OnDisconnect — шов для метрики разрыва шины (NFR-16,
	// bsetup_push_bus_disconnect_total): через него внешний код видит и число
	// разрывов, и растущую паузу между попытками. Вызывается перед паузой, из
	// горутины приёма.
	OnDisconnect func(attempt int, delay time.Duration, err error)

	Logger *slog.Logger
}

// Bus — межинстансная доставка через Redis pub/sub (FR-37). Локальную доставку
// шина не выполняет: своим соединениям сообщение уже разослал hub.
type Bus struct {
	client  *goredis.Client
	pool    pool
	channel string
	origin  string

	delay    time.Duration
	maxDelay time.Duration
	readIdle time.Duration

	onDisconnect func(attempt int, delay time.Duration, err error)
	log          *slog.Logger
}

func NewBus(o BusOptions) (*Bus, error) {
	pl := newPool(o.OpTimeout, o.MaxOpenConns)
	client, err := newClient(o.DSN, pl)
	if err != nil {
		return nil, err
	}

	b := &Bus{
		client:       client,
		pool:         pl,
		channel:      busChannel(prefixOr(o.KeyPrefix)),
		origin:       o.Origin,
		delay:        o.ReconnectDelay,
		maxDelay:     o.ReconnectMaxDelay,
		readIdle:     o.ReadIdle,
		onDisconnect: o.OnDisconnect,
		log:          o.Logger,
	}
	// Нулевое значение означает «не задано»: пауза в ноль превратила бы
	// переподключение в busy-loop, а нулевой срок тишины — в непрерывный пинг.
	if b.delay <= 0 {
		b.delay = defaultReconnectDelay
	}
	if b.maxDelay < b.delay {
		b.maxDelay = max(defaultReconnectMaxDelay, b.delay)
	}
	if b.readIdle <= 0 {
		b.readIdle = defaultReadIdle
	}
	if b.log == nil {
		b.log = slog.Default()
	}
	return b, nil
}

// busChannel — имя канала pub/sub. Номер базы из DSN канал не разделяет:
// PUBLISH и SUBSCRIBE к базе не привязаны (см. defaultKeyPrefix).
func busChannel(prefix string) string { return prefix + ":bus" }

// Close закрывает клиента. Горутину приёма останавливает контекст Subscribe, а
// не закрытие: порядок остановки процесса задаёт internal/app.
func (b *Bus) Close() error { return b.client.Close() }

// Ping отвечает на вопрос /readyz о доступности порта. Спрашивается то же
// соединение, которым идёт публикация, а не подписка: у неё своё, и её разрыв
// виден счётчиком bsetup_push_bus_disconnect_total.
func (b *Bus) Ping(ctx context.Context) error {
	ctx, cancel := b.pool.op(ctx)
	defer cancel()
	return b.client.Ping(ctx).Err()
}

// Publish отправляет конверты остальным инстансам одной операцией, не дольше
// bus.op_timeout (ADR-0053). Пачка уходит конвейером go-redis: команды PUBLISH
// пишутся одним соединением подряд, Redis исполняет их в порядке прихода, и
// подписчики получают конверты в порядке аргументов. Круг до сервера один на
// пачку, а не на конверт. Конверт, который не кодируется, отказывает всей
// пачке до отправки: на проводе её не будет, а отказ несёт push.ErrUnsendable —
// повтор его не исправит, и ядро пачку не повторяет (ADR-0080).
func (b *Bus) Publish(ctx context.Context, envs ...push.Envelope) error {
	raws := make([][]byte, 0, len(envs))
	for _, env := range envs {
		raw, err := encodeEnvelope(env)
		if err != nil {
			return fmt.Errorf("%w: %w", push.ErrUnsendable, err)
		}
		raws = append(raws, raw)
	}
	ctx, cancel := b.pool.op(ctx)
	defer cancel()
	switch len(raws) {
	case 0:
		return nil
	case 1:
		if err := b.client.Publish(ctx, b.channel, raws[0]).Err(); err != nil {
			return fmt.Errorf("публикация конверта на шину: %w", err)
		}
		return nil
	}
	_, err := b.client.Pipelined(ctx, func(p goredis.Pipeliner) error {
		for _, raw := range raws {
			p.Publish(ctx, b.channel, raw)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("публикация %d конвертов на шину: %w", len(raws), err)
	}
	return nil
}

// Subscribe открывает поток конвертов, опубликованных другими инстансами.
// Первая попытка подписки — синхронная: публикация, отправленная сразу за
// Subscribe, иначе потерялась бы, потому что у pub/sub нет хранения. Неудача
// первой попытки подписку не отменяет — поток остаётся живым, а цикл приёма
// переподключается сам (docs/architecture.md §9).
func (b *Bus) Subscribe(ctx context.Context) (<-chan push.Envelope, error) {
	stream := make(chan push.Envelope, streamBuffer)
	ps, err := b.open(ctx)
	if err != nil {
		b.log.Error("подписка на шину не установлена", slog.Any("error", err))
	}
	go b.run(ctx, ps, err, stream)
	return stream, nil
}
