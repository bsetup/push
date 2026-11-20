//go:build backends

package redis

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/bustest"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Драйвер проходит общий контрактный набор порта Bus (NFR-10). Шины одного
// теста делят один канал Redis: один транспорт, два процесса.
func TestBusSatisfiesPortContract(t *testing.T) {
	dsn := requireDSN(t)

	bustest.Run(t, func(t *testing.T, o bustest.Options) push.Bus {
		b, err := NewBus(BusOptions{DSN: dsn, Origin: o.Origin, KeyPrefix: testPrefix(t)})
		require.NoErrorf(t, err, "шина инстанса %q обязана открываться", o.Origin)
		t.Cleanup(func() { _ = b.Close() })
		return b
	})
}

// Отмена контекста закрывает поток, даже когда горутина приёма уже стоит в
// чтении из сокета: иначе поток закрылся бы по сроку тишины (defaultReadIdle),
// а с ним затянулась бы остановка процесса (см. Bus.receive). Тест вводит
// горутину в чтение приёмом конверта; контрактный набор не гарантирует, что к
// отмене она уже читает.
func TestBusStreamClosesOnCancelWhileReading(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)

	b, err := NewBus(BusOptions{DSN: dsn, Origin: "host-b-1-b", KeyPrefix: prefix})
	require.NoErrorf(t, err, "шина обязана открываться")
	t.Cleanup(func() { _ = b.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := b.Subscribe(ctx)
	require.NoErrorf(t, err, "подписка на шину обязана открываться")

	sender, err := NewBus(BusOptions{DSN: dsn, Origin: "host-a-1-a", KeyPrefix: prefix})
	require.NoErrorf(t, err, "шина издателя обязана открываться")
	t.Cleanup(func() { _ = sender.Close() })
	require.NoErrorf(t, sender.Publish(t.Context(), envelope("вход в чтение")), "публикация конверта обязана пройти")
	select {
	case _, ok := <-stream:
		require.Truef(t, ok, "поток обязан отдать конверт до отмены")
	case <-time.After(5 * time.Second):
		t.Fatal("конверт не пришёл за пять секунд")
	}

	cancel()

	select {
	case _, ok := <-stream:
		assert.Falsef(t, ok, "после отмены контекста поток обязан закрыться, а не отдавать конверты")
	case <-time.After(time.Second):
		t.Fatal("отмена контекста не закрыла поток за секунду: горутина приёма ждёт срока тишины")
	}
}

// Посторонняя или битая запись в канале шины пропускается с записью в лог
// (NFR-13), и следующий конверт доходит: канал общий, и одно сообщение не
// должно останавливать доставку между процессами.
func TestBusSurvivesUndecodableMessage(t *testing.T) {
	dsn := requireDSN(t)
	logs := newLogBuffer()
	prefix := testPrefix(t)

	b, err := NewBus(BusOptions{DSN: dsn, Origin: "host-b-1-b", KeyPrefix: prefix, Logger: logs.logger()})
	require.NoErrorf(t, err, "шина обязана открываться")
	t.Cleanup(func() { _ = b.Close() })
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")

	require.NoErrorf(t, rawClient(t).Publish(t.Context(), busChannel(prefix), "не конверт вовсе").Err(),
		"публикация мусора в канал шины обязана пройти: канал общий, и писать в него может кто угодно")

	sender, err := NewBus(BusOptions{DSN: dsn, Origin: "host-a-1-a", KeyPrefix: prefix})
	require.NoErrorf(t, err, "шина издателя обязана открываться")
	t.Cleanup(func() { _ = sender.Close() })
	require.NoErrorf(t, sender.Publish(t.Context(), envelope("после мусора")), "публикация конверта обязана пройти")

	select {
	case env, ok := <-stream:
		require.Truef(t, ok, "поток обязан остаться живым после неразбираемого сообщения")
		assert.Equalf(t, "после мусора", env.Message.GetBody(), "конверт, пришедший после мусора, обязан дойти целым")
	case <-time.After(5 * time.Second):
		t.Fatalf("после неразбираемого сообщения поток замолчал: доставка потеряна целиком")
	}
	assert.Truef(t, logs.has("конверт с шины не разобран"),
		"неразбираемое сообщение обязано оставлять запись в логе, а не исчезать молча (NFR-13)")
}

// Разрыв подписки и её восстановление видны в потоке отметками: Broken одна на
// разрыв, сколько бы ни было попыток переподключения, а за ней Resync раньше
// первого конверта восстановленной подписки (см. Bus.run, ADR-0044).
func TestBusMarksBreakAndRecoveryInStream(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	px := newProxy(t, dsn)
	breaks := &busBreaks{}

	b, err := NewBus(BusOptions{
		DSN:               px.dsn(),
		Origin:            "host-b-1-b",
		KeyPrefix:         prefix,
		ReconnectDelay:    10 * time.Millisecond,
		ReconnectMaxDelay: 20 * time.Millisecond,
		OnDisconnect:      breaks.record,
	})
	require.NoErrorf(t, err, "шина обязана открываться")
	t.Cleanup(func() { _ = b.Close() })
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")
	next := func(what string) push.Envelope {
		t.Helper()
		select {
		case env, ok := <-stream:
			require.Truef(t, ok, "поток обязан жить: ждали %s", what)
			return env
		case <-time.After(5 * time.Second):
			t.Fatalf("за пять секунд в потоке не появилась %s", what)
			return push.Envelope{}
		}
	}

	px.Break()
	assert.Truef(t, next("отметка разрыва").Broken, "первым после разрыва в потоке обязана идти отметка Broken")
	require.Eventuallyf(t, func() bool { return breaks.count() >= 3 }, 5*time.Second, 5*time.Millisecond,
		"драйвер обязан пробовать переподключиться")
	px.Repair()

	env := next("отметка восстановления")
	assert.Truef(t, env.Resync, "за несколькими попытками одного разрыва — одна отметка Broken, а следом Resync: %+v", env)
	assert.Falsef(t, env.Broken, "отметка восстановления — не отметка разрыва: %+v", env)
}

// Тишина в канале не разрыв: подписка переживает любое число сроков ReadIdle
// подряд без переподключения. Срок нужен для пинга, который находит
// исчезнувшую сеть без FIN (см. Bus.receive).
func TestBusSurvivesIdlePeriodsWithoutReconnect(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	breaks := &busBreaks{}

	b, err := NewBus(BusOptions{
		DSN:          dsn,
		Origin:       "host-b-1-b",
		KeyPrefix:    prefix,
		ReadIdle:     20 * time.Millisecond,
		OnDisconnect: breaks.record,
	})
	require.NoErrorf(t, err, "шина обязана открываться")
	t.Cleanup(func() { _ = b.Close() })
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")

	// Десяток сроков ожидания подряд: при трактовке тишины как разрыва этого
	// хватает на десяток переподключений.
	time.Sleep(200 * time.Millisecond)

	sender, err := NewBus(BusOptions{DSN: dsn, Origin: "host-a-1-a", KeyPrefix: prefix})
	require.NoErrorf(t, err, "шина издателя обязана открываться")
	t.Cleanup(func() { _ = sender.Close() })
	require.NoErrorf(t, sender.Publish(t.Context(), envelope("после тишины")), "публикация обязана пройти")

	select {
	case env, ok := <-stream:
		require.Truef(t, ok, "поток обязан пережить простой")
		assert.Equalf(t, "после тишины", env.Message.GetBody(), "после простоя доставка обязана работать")
	case <-time.After(5 * time.Second):
		t.Fatalf("после простоя подписка замолчала")
	}
	assert.Zerof(t, breaks.count(), "простой не разрыв: переподключаться из-за тишины в канале нечего")
}

// Публикация на недоступный сервер Redis отвечает ошибкой: ядро пишет её в
// лог и продолжает локальную доставку (docs/architecture.md §9, NFR-13).
func TestBusPublishReportsUnreachableRedis(t *testing.T) {
	b, err := NewBus(BusOptions{DSN: "redis://127.0.0.1:1/0", Origin: "host-a-1-a", KeyPrefix: "bspush-test"})
	require.NoErrorf(t, err, "шина обязана открываться без сети: адрес проверяется, соединение — нет")
	t.Cleanup(func() { _ = b.Close() })

	require.Errorf(t, b.Publish(t.Context(), envelope("некуда")),
		"публикация на недоступный Redis обязана отвечать ошибкой, а не молчаливой потерей (NFR-13)")
}

// Подписка, не установившаяся с первой попытки, оставляет запись в логе
// (NFR-13): эксплуатанту нужно знать об этом сразу. Subscribe при этом
// возвращает живой поток без ошибки, а переподключением занимается цикл
// приёма.
func TestBusReportsUnreachableRedisOnSubscribe(t *testing.T) {
	logs := newLogBuffer()
	b, err := NewBus(
		BusOptions{DSN: "redis://127.0.0.1:1/0", Origin: "host-b-1-b", KeyPrefix: "bspush-test", Logger: logs.logger()},
	)
	require.NoErrorf(t, err, "шина обязана открываться без сети")
	t.Cleanup(func() { _ = b.Close() })

	stream, err := b.Subscribe(t.Context())

	require.NoErrorf(t, err, "недоступный Redis не отменяет подписку: доставка восстановится сама")
	require.NotNilf(t, stream, "поток конвертов обязан существовать и при недоступном Redis")
	assert.Truef(t, logs.has("подписка на шину не установлена"),
		"неудачная подписка обязана оставлять запись в логе, а не считаться установленной (NFR-13)")
}

// Неразбираемый адрес даёт отказ при создании драйвера: неработоспособная
// конфигурация валит старт процесса.
func TestBusRejectsMalformedDSN(t *testing.T) {
	_, err := NewBus(BusOptions{DSN: "не адрес вовсе", Origin: "host-a-1-a"})

	require.Errorf(t, err, "неразбираемый адрес Redis обязан давать отказ при создании драйвера")
}

// busBreaks считает разрывы связи, о которых сообщил драйвер.
type busBreaks struct {
	mu sync.Mutex
	n  int
}

func (b *busBreaks) record(_ int, _ time.Duration, _ error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.n++
}

func (b *busBreaks) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.n
}

// envelope — конверт с одним приватным получателем.
func envelope(body string) push.Envelope {
	id, err := channel.ParseID("aa000000000000000000000000000001")
	if err != nil {
		panic("идентификатор канала теста обязан разбираться")
	}
	return push.Envelope{
		Origin:  "host-a-1-a",
		Tenant:  "portal-a",
		Rcpt:    []channel.Ref{{Private: id}},
		Message: &pb.OutgoingMessage{Id: make([]byte, 13), Body: body, Expiry: 60, Created: 1785240000},
	}
}
