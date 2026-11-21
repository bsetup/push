package redis

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// Запись и чтение потока шины командами Redis (ADR-0080): якорь, страница от
// позиции, ожидание новой записи. Решения о прочитанном — в bus_stream.go,
// о политике вытеснения — в bus_policy.go.

// tail — источник чтения одной подписки (source): свой клиент на одно
// соединение. Блокирующее чтение go-redis отмены контекста не слышит, и
// остановить его можно, только закрыв клиента (Bus.Subscribe).
type tail struct {
	b *Bus
	c *goredis.Client
}

// anchor ставит якорь процесса в поток и отвечает позицией на нём. Запись
// и позиция собираются из одних полей: отпечаток позиции — ровно то, что
// вернёт страница XRANGE. Удачный якорь — связь с Redis шины: по ней
// спрашивается политика вытеснения, пока Redis на вопрос не ответил
// (bus_policy.go).
func (t *tail) anchor(ctx context.Context) (position, error) {
	ctx, cancel := t.b.pool.op(ctx)
	defer cancel()
	values := map[string]any{fieldAnchor: t.b.anchorValue()}
	id, err := t.c.XAdd(ctx, t.b.entry(trimBelow(t.b.last.Load(), t.b.retention), values)).Result()
	if err != nil {
		return position{}, fmt.Errorf("якорь в потоке шины: %w", err)
	}
	t.b.advance(id)
	t.checkPolicy(ctx)
	return positionOf(goredis.XMessage{ID: id, Values: values}), nil
}

// page читает страницу потока от записи from включительно, в сроке операции
// шины.
func (t *tail) page(ctx context.Context, from string) ([]goredis.XMessage, error) {
	ctx, cancel := t.b.pool.op(ctx)
	defer cancel()
	page, err := t.c.XRangeN(ctx, t.b.stream, from, "+", readCount+1).Result()
	if err != nil {
		return nil, fmt.Errorf("чтение потока шины: %w", err)
	}
	return page, nil
}

// wait ждёт записи за after не дольше ReadIdle; goredis.Nil — тишина. Ответа
// сервера ждёт и сверх срока: go-redis ставит сокету срок чтения из меньшего
// из двух — срока контекста (ReadIdle + op_timeout, ContextTimeoutEnabled в
// redis.go) и срока блокировки с запасом в 10 с. Ответа нет и тогда — связь
// замёрзла без закрытия TCP, и это разрыв.
func (t *tail) wait(ctx context.Context, after string) error {
	ctx, cancel := context.WithTimeout(ctx, t.b.readIdle+t.b.pool.opTimeout)
	defer cancel()
	start := time.Now()
	err := t.c.XRead(ctx, &goredis.XReadArgs{Streams: []string{t.b.stream, after}, Count: 1, Block: t.b.readIdle}).Err()
	if err == nil || errors.Is(err, goredis.Nil) {
		return err
	}
	return waitFailure(err, time.Since(start), t.b.readIdle)
}

// waitFailure называет отказ ожидания записи. «Сервер не ответил» — только
// когда срок ожидания вышел: истёк срок контекста или сокета, ожидание
// длилось не меньше ReadIdle, и это не подключение. Обрыв связи (EOF при
// перезапуске Redis), отмена при остановке и таймаут подключения — go-redis
// повторяет его до трёх раз, и выходит он раньше срока ожидания, — молчанием
// замёрзшей связи не названы (deployment.md §8.2).
func waitFailure(err error, waited, idle time.Duration) error {
	var (
		netErr net.Error
		opErr  *net.OpError
	)
	expired := errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout()
	dial := errors.As(err, &opErr) && opErr.Op == "dial"
	if expired && !dial && waited >= idle {
		return fmt.Errorf("ожидание записи потока шины: сервер не ответил дольше %s: %w", idle, err)
	}
	return fmt.Errorf("ожидание записи потока шины: %w", err)
}

// entry — запись потока; below — порог обрезки MINID ~ или пустая строка,
// если порога нет. Обрезка приблизительная: Redis снимает только целые узлы
// потока, и это дешевле точной.
func (b *Bus) entry(below string, values map[string]any) *goredis.XAddArgs {
	return &goredis.XAddArgs{Stream: b.stream, MinID: below, Approx: true, Values: values}
}

// anchorValue — значение очередного якоря процесса: uid и номер якоря. Номер
// делает якоря одного процесса различимыми по отпечатку (positionOf): якорь,
// заведённый заново в потоке после потери данных, не совпадёт с прежним.
func (b *Bus) anchorValue() string {
	return b.origin + " " + strconv.FormatUint(b.anchors.Add(1), 10)
}

// advance запоминает миллисекунды ID записи, которую процесс только что
// добавил в поток: часы Redis для порога обрезки (trimBelow). Запоминается
// последний ответ, а не наибольший. Наибольший застрял бы впереди часов
// Redis, когда поток потерян, а часы отстают от прежних ID больше чем на срок
// хранения (исправленные часы, ушедшие вперёд; переключение на узел с
// перекосом): каждая запись резала бы новый поток порогом выше всех его ID, и
// позиции читателей пропадали бы раз за разом. Последний ответ догоняет часы
// следующей же записью. Записи добавляют несколько горутин, и ответ одной
// бывает чуть старше ответа другой: порог тогда на миллисекунды раньше, и
// поток хранится на столько же дольше.
func (b *Bus) advance(id string) {
	if ms, ok := idMillis(id); ok {
		b.last.Store(ms)
	}
}
