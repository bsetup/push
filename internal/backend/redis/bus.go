package redis

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/push"
)

const (
	// Пауза перед первой попыткой переподключения и её потолок
	// (docs/architecture.md §9). Экспонента нужна не ради вежливости к Redis, а
	// ради самого кластера: лежащий полчаса инстанс иначе собирал бы на себя
	// шторм подключений от всех процессов сразу.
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

	// ReconnectDelay и ReconnectMaxDelay — стартовая пауза переподключения и её
	// потолок; пауза удваивается на каждой неудачной попытке подряд и
	// сбрасывается на успешной.
	ReconnectDelay    time.Duration
	ReconnectMaxDelay time.Duration

	// ReadIdle — срок тишины, после которого связь проверяется пингом.
	ReadIdle time.Duration

	// OnDisconnect — шов для метрики разрыва шины (NFR-16): счётчики появятся в
	// шаге 13, а до тех пор это единственный способ увидеть и число разрывов, и
	// растущую паузу между попытками. Вызывается перед паузой, из горутины
	// приёма.
	OnDisconnect func(attempt int, delay time.Duration, err error)

	Logger *slog.Logger
}

// Bus — межинстансная доставка через Redis pub/sub (FR-37). Локальную доставку
// шина не выполняет: своим соединениям сообщение уже разослал hub.
type Bus struct {
	client  *goredis.Client
	channel string
	origin  string

	delay    time.Duration
	maxDelay time.Duration
	readIdle time.Duration

	onDisconnect func(attempt int, delay time.Duration, err error)
	log          *slog.Logger
}

func NewBus(o BusOptions) (*Bus, error) {
	client, err := newClient(o.DSN)
	if err != nil {
		return nil, err
	}

	b := &Bus{
		client:       client,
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

// busChannel — имя канала pub/sub. Номер базы из DSN его не заменяет: команды
// PUBLISH и SUBSCRIBE к базе не привязаны вовсе (см. defaultKeyPrefix).
func busChannel(prefix string) string { return prefix + ":bus" }

// Close закрывает клиента. Горутину приёма останавливает контекст Subscribe, а
// не закрытие: порядок остановки процесса задаёт internal/app.
func (b *Bus) Close() error { return b.client.Close() }

// Ping отвечает на вопрос /readyz о доступности порта. Спрашивается то же
// соединение, которым идёт публикация, а не подписка: у неё своё, и её разрыв
// виден счётчиком bsetup_push_bus_disconnect_total.
func (b *Bus) Ping(ctx context.Context) error { return b.client.Ping(ctx).Err() }

// Publish отправляет конверт остальным инстансам.
func (b *Bus) Publish(ctx context.Context, env push.Envelope) error {
	raw, err := encodeEnvelope(env)
	if err != nil {
		return err
	}
	if err := b.client.Publish(ctx, b.channel, raw).Err(); err != nil {
		return fmt.Errorf("публикация конверта на шину: %w", err)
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

// run ведёт подписку от первого подключения до отмены контекста: читает, а на
// разрыве переподключается с растущей паузой.
func (b *Bus) run(ctx context.Context, ps *goredis.PubSub, cause error, stream chan<- push.Envelope) {
	defer close(stream)

	attempt := 0
	for ctx.Err() == nil {
		if ps == nil {
			attempt++
			delay := b.backoff(attempt)
			b.reportBreak(attempt, delay, cause)
			if !sleep(ctx, delay) {
				return
			}
			if ps, cause = b.open(ctx); cause != nil {
				continue
			}
			attempt = 0
			b.log.Info("подписка на шину восстановлена")
		}

		cause = b.receive(ctx, ps, stream)
		_ = ps.Close()
		ps = nil
	}
}

// open подписывается на канал шины и дожидается подтверждения: Subscribe лишь
// пишет команду, а установленной подписка становится по ответу сервера.
func (b *Bus) open(ctx context.Context) (*goredis.PubSub, error) {
	ps := b.client.Subscribe(ctx, b.channel)
	if _, err := ps.Receive(ctx); err != nil {
		_ = ps.Close()
		return nil, fmt.Errorf("подписка на канал шины: %w", err)
	}
	return ps, nil
}

// receive читает канал шины до разрыва или отмены контекста.
func (b *Bus) receive(ctx context.Context, ps *goredis.PubSub, stream chan<- push.Envelope) error {
	for {
		raw, err := ps.ReceiveTimeout(ctx, b.readIdle)
		if err != nil {
			var netErr net.Error
			if ctx.Err() != nil || !errors.As(err, &netErr) || !netErr.Timeout() {
				return err
			}
			if perr := ps.Ping(ctx); perr != nil {
				return perr
			}
			continue
		}

		msg, ok := raw.(*goredis.Message)
		if !ok {
			// Подтверждение подписки и понг: полезной нагрузки в них нет.
			continue
		}
		env, err := decodeEnvelope([]byte(msg.Payload))
		if err != nil {
			// Канал общий, и написать в него может кто угодно: одно постороннее
			// сообщение не имеет права уносить с собой межинстансную доставку
			// целиком (NFR-13).
			b.log.Error("конверт с шины не разобран", slog.Any("error", err))
			continue
		}
		if env.Origin == b.origin {
			// Собственная публикация: своим соединениям она доставлена при
			// публикации, и второй раз ушла бы тем же сокетам (FR-38).
			continue
		}

		select {
		case stream <- env:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// reportBreak сообщает о разрыве: лог обязателен (NFR-13), метрика придёт в
// шаг 13 через шов OnDisconnect (NFR-16).
func (b *Bus) reportBreak(attempt int, delay time.Duration, cause error) {
	b.log.Error("связь с шиной потеряна",
		slog.Int("attempt", attempt),
		slog.Duration("retry_in", delay),
		slog.Any("error", cause))
	if b.onDisconnect != nil {
		b.onDisconnect(attempt, delay, cause)
	}
}

// backoff — пауза перед попыткой номер attempt: удвоение от стартовой до
// потолка. Сдвиг ограничен явно, иначе на длинной аварии он ушёл бы за
// разрядность и пауза схлопнулась бы в ноль.
func (b *Bus) backoff(attempt int) time.Duration {
	const maxShift = 32
	if attempt < 1 {
		attempt = 1
	}
	shift := min(attempt-1, maxShift)
	delay := b.delay << shift
	if delay <= 0 || delay > b.maxDelay {
		return b.maxDelay
	}
	return delay
}

// sleep ждёт паузу, отвечая false, если ждать больше некому.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
