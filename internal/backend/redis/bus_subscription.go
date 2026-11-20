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

// Жизнь подписки шины: приём конвертов, разрыв и переподключение с растущей
// паузой (docs/architecture.md §9). Публикация и сборка драйвера — в bus.go.

// run ведёт подписку от первого подключения до отмены контекста: читает, а на
// разрыве переподключается с растущей паузой.
func (b *Bus) run(ctx context.Context, ps *goredis.PubSub, cause error, stream chan<- push.Envelope) {
	defer close(stream)

	attempt := 0
	for ctx.Err() == nil {
		if ps == nil {
			attempt++
			if attempt == 1 && !mark(ctx, stream, push.Envelope{Broken: true}) {
				// Разрыв отмечается в потоке один раз и до попыток
				// переподключения: пока подписка в разрыве, ядро не
				// обновляет знание о других процессах, потому что реестр
				// процессов мог быть стёрт тем же сбоем (peers.go, ADR-0044).
				return
			}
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
			// Конверты, опубликованные за разрыв, потеряны: у pub/sub нет
			// хранения. Отметка уходит в поток до первого конверта
			// восстановленной подписки: ядро решит, снимать ли локальные
			// соединения, и клиенты снятых докачают пропущенное по курсору
			// (peers.go, ADR-0044).
			if !mark(ctx, stream, push.Envelope{Resync: true}) {
				_ = ps.Close()
				return
			}
		}

		cause = b.receive(ctx, ps, stream)
		_ = ps.Close()
		ps = nil
	}
}

// open подписывается на канал шины и дожидается подтверждения: Subscribe лишь
// пишет команду, а установленной подписка становится по ответу сервера. Вся
// подписка (подключение, рукопожатие, ответ) укладывается в срок операции
// шины: контекст подписки срока не несёт, и без своего срока go-redis
// дозванивался бы до пяти раз по DialTimeout, а рукопожатия и ответа ждал бы
// по сроку чтения или до таймаутов TCP. Приём с шины всё это время не отметил
// бы разрыва, потому что первая попытка идёт внутри Subscribe, до цикла
// приёма. Дальше подписка читает с контекстом цикла приёма: срок open её не
// касается (сохранённый go-redis контекст первого чтения нужен лишь Sentinel).
func (b *Bus) open(ctx context.Context) (*goredis.PubSub, error) {
	ctx, cancel := b.pool.op(ctx)
	defer cancel()
	ps := b.client.Subscribe(ctx, b.channel)
	if _, err := ps.ReceiveTimeout(ctx, b.pool.opTimeout); err != nil {
		_ = ps.Close()
		return nil, fmt.Errorf("подписка на канал шины: %w", err)
	}
	return ps, nil
}

// receive читает канал шины до разрыва или отмены контекста. Отмену чтение из
// сокета само не замечает: go-redis берёт у контекста только срок, а у
// подписки его нет. Без закрытия подписки по отмене поток закрывался бы лишь
// по сроку тишины, и остановка процесса ждала бы этот срок.
//
// Тишина дольше срока — повод для пинга, а пинг без ответа в срок операции
// шины — разрыв: запись пинга в сокет проходит и тогда, когда сервер уже не
// отвечает, и без учёта ответа замёрзшая связь пинговалась бы до таймаутов
// TCP, теряя межинстансную доставку без отметки разрыва. Ответом считается
// любой ответ сервера: понг, конверт, подтверждение.
func (b *Bus) receive(ctx context.Context, ps *goredis.PubSub, stream chan<- push.Envelope) error {
	stop := context.AfterFunc(ctx, func() { _ = ps.Close() })
	defer stop()
	pinged := false
	for {
		wait := b.readIdle
		if pinged {
			wait = b.pool.opTimeout
		}
		raw, err := ps.ReceiveTimeout(ctx, wait)
		if err != nil {
			var netErr net.Error
			if ctx.Err() != nil || !errors.As(err, &netErr) || !netErr.Timeout() {
				return err
			}
			if pinged {
				return fmt.Errorf("пинг подписки шины без ответа дольше %s: %w", wait, err)
			}
			if perr := ps.Ping(ctx); perr != nil {
				return perr
			}
			pinged = true
			continue
		}
		pinged = false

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

// reportBreak сообщает о разрыве: лог обязателен (NFR-13), метрика — через шов
// OnDisconnect (NFR-16).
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

// mark ставит отметку в поток, отвечая false, если принимать её больше
// некому.
func mark(ctx context.Context, stream chan<- push.Envelope, env push.Envelope) bool {
	select {
	case stream <- env:
		return true
	case <-ctx.Done():
		return false
	}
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
