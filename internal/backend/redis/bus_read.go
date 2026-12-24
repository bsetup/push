package redis

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/push"
)

// Чтение потока шины: от своей позиции до разрыва, затем переподключение с
// растущей паузой (site/content/docs/architecture/failures.md §9) и дочитывание пропущенного
// (bus_resume.go). Публикация и сборка драйвера — в bus.go, решения о потоке
// — в bus_stream.go, команды Redis — в bus_tail.go.

// source — поток шины глазами читателя одной подписки: страница от записи
// from включительно, ожидание записи за after (goredis.Nil — тишина) и
// якорь. У драйвера это tail над клиентом Redis; тесты чтения подставляют
// свой источник, без сервера.
type source interface {
	page(ctx context.Context, from string) ([]goredis.XMessage, error)
	wait(ctx context.Context, after string) error
	anchor(ctx context.Context) (position, error)
}

// errLost — позиция читателя пропала из потока без разрыва связи: стёрт ключ,
// вытеснение, обрезка за позицию. Чтение идёт дальше путём разрыва: отметка
// Broken, затем Resync (bus_resume.go).
var errLost = errors.New("позиция в потоке шины не найдена: записи за ней могли пропасть")

// run ведёт чтение от подписки до отмены контекста: читает от позиции pos, а
// на разрыве переподключается с растущей паузой. Пустая pos и cause — первая
// подписка не установилась.
func (b *Bus) run(ctx context.Context, src source, pos position, cause error, stream chan<- push.Envelope) {
	defer close(stream)

	attempt := 0
	for ctx.Err() == nil {
		if cause != nil {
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
			var resumed position
			if resumed, cause = b.resume(ctx, src, pos, stream); cause != nil {
				continue
			}
			pos, attempt = resumed, 0
		}
		pos, cause = b.follow(ctx, src, pos, stream)
	}
}

// follow читает поток от позиции до разрыва или отмены контекста и отвечает
// позицией последней прочитанной записи. Каждое чтение — страница XRANGE от
// самой позиции, и первая её запись доказывает непрерывность (continues);
// блокирующее XREAD лишь ждёт новой записи, а читает её следующая страница.
// Так между позицией, проверенной страницей, и выданными записями нет окна, в
// котором поток мог быть стёрт и заведён заново.
//
// Тишина дольше срока ReadIdle — повод для якоря: позиция переходит на
// свежую запись чтением следующей страницы, а не присваиванием — иначе
// чужие записи, вставшие между сроком и якорем, остались бы позади. Простой
// дольше срока хранения поэтому ложного Resync не даёт.
func (b *Bus) follow(ctx context.Context, src source, pos position, stream chan<- push.Envelope) (position, error) {
	for {
		page, err := src.page(ctx, pos.id)
		if err != nil {
			return pos, err
		}
		after, ok := continues(pos, page)
		if !ok {
			return pos, fmt.Errorf("%w: позиция %s", errLost, pos.id)
		}
		for _, m := range after {
			if !b.deliver(ctx, m, stream) {
				return pos, ctx.Err()
			}
		}
		if len(after) > 0 {
			pos = positionOf(after[len(after)-1])
		}
		if len(after) == readCount {
			continue
		}
		switch err := src.wait(ctx, pos.id); {
		case errors.Is(err, goredis.Nil):
			if _, aerr := src.anchor(ctx); aerr != nil {
				return pos, aerr
			}
		case err != nil:
			return pos, err
		}
	}
}

// deliver отдаёт запись потока приёмнику ядра, отвечая false, если отдавать
// больше некому. Якорь и собственный конверт процесса не отдаются (FR-38),
// неразборчивая запись — с записью в журнал: поток общий, и одна посторонняя
// запись не имеет права уносить с собой межинстансную доставку целиком
// (NFR-13).
func (b *Bus) deliver(ctx context.Context, m goredis.XMessage, stream chan<- push.Envelope) bool {
	env, _, anchor, err := entryOf(m)
	switch {
	case err != nil:
		b.log.Error("конверт с шины не разобран", slog.String("id", m.ID), slog.Any("error", err))
		return true
	case anchor, env.Origin == b.origin:
		return true
	}
	return mark(ctx, stream, env)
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

// mark ставит конверт или отметку в поток, отвечая false, если принимать их
// больше некому.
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
