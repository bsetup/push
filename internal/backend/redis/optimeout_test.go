//go:build backends

package redis

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/push"
)

// Замёрзший Redis — TCP жив, ответа нет (docker pause, перегруженный сервер) —
// не держит операцию порта дольше её срока. Без срока go-redis ждал ответа
// ReadTimeout и повторял команду ещё трижды: публикация на шину шла около
// десяти секунд (П4-06), и столько же стояла горутина издателя, а с
// конвейером арендатора (шаги 20–21) — и весь арендатор.
func TestOperationsOnFrozenRedisFailWithinOpTimeout(t *testing.T) {
	const opTimeout = 300 * time.Millisecond
	// Запас на планировщик и -race: проверяется порядок величины — доли
	// секунды вместо десяти секунд, — а не точность таймера.
	const limit = opTimeout + 700*time.Millisecond

	dsn := requireDSN(t)
	px := newProxy(t, dsn)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })

	bus, err := NewBus(BusOptions{DSN: px.dsn(), Origin: "host-a-1-a", KeyPrefix: prefix, OpTimeout: opTimeout})
	require.NoErrorf(t, err, "шина обязана собираться")
	t.Cleanup(func() { _ = bus.Close() })
	st, err := NewStore(t.Context(), StoreOptions{DSN: px.dsn(), KeyPrefix: prefix, OpTimeout: opTimeout})
	require.NoErrorf(t, err, "хранилище обязано собираться")
	t.Cleanup(func() { _ = st.Close() })
	pr, err := NewPresence(PresenceOptions{DSN: px.dsn(), KeyPrefix: prefix, OpTimeout: opTimeout})
	require.NoErrorf(t, err, "присутствие обязано собираться")
	t.Cleanup(func() { _ = pr.Close() })

	// Соединения пула заводятся до заморозки: замерзает сервер, с которым
	// процесс уже работал, а не тот, до которого он не дозвонился.
	refs := []channel.Ref{{Private: parseID(t, "aa000000000000000000000000000001")}}
	require.NoErrorf(t, bus.Publish(t.Context(), envelope("до заморозки")), "публикация до заморозки обязана пройти")
	_, err = st.NextID(t.Context(), "portal-a")
	require.NoErrorf(t, err, "выдача mid до заморозки обязана пройти")
	require.NoErrorf(t, pr.Touch(t.Context(), "portal-a", refs), "отметка до заморозки обязана пройти")

	px.Freeze()

	ops := map[string]func(ctx context.Context) error{
		"Bus.Publish": func(ctx context.Context) error { return bus.Publish(ctx, envelope("в заморозку")) },
		"Store.NextID": func(ctx context.Context) error {
			_, err := st.NextID(ctx, "portal-a")
			return err
		},
		"Store.Commit": func(ctx context.Context) error {
			_, err := st.Commit(ctx, "portal-a", []push.Draft{commitDraft("в заморозку", refs...)})
			if err != nil && !errors.Is(err, push.ErrUncertain) {
				// Скрипт ушёл, ответа нет: фиксация могла и пройти, и
				// повторять такую партию ядро не вправе (ADR-0040).
				return fmt.Errorf("отказ партии на замёрзшем Redis обязан быть неизвестным исходом: %w", err)
			}
			return err
		},
		"Store.LastID": func(ctx context.Context) error {
			_, err := st.LastID(ctx, "portal-a", refs)
			return err
		},
		"Presence.Touch": func(ctx context.Context) error { return pr.Touch(ctx, "portal-a", refs) },
		"Presence.Online": func(ctx context.Context) error {
			_, err := pr.Online(ctx, "portal-a", refs)
			return err
		},
		"Presence.PublishStats": func(ctx context.Context) error {
			return pr.PublishStats(ctx, push.ProcessStats{UID: "host-a-1-a"})
		},
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			// Страховочный срок теста: без срока в драйвере операция иначе
			// шла бы до своих ReadTimeout и повторов.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			start := time.Now()
			err := op(ctx)
			elapsed := time.Since(start)

			require.Errorf(t, err, "%s на замёрзшем Redis обязана отказывать", name)
			assert.NotContainsf(t, err.Error(), "обязан быть неизвестным исходом", "%s: %v", name, err)
			assert.Lessf(t, elapsed, limit, "%s на замёрзшем Redis обязана сдаваться за op_timeout = %s, шла %s",
				name, opTimeout, elapsed)
		})
	}
}

// Пул соединений ограничен max_open_conns: операции сверх предела ждут
// свободного соединения в пределах своего срока, а не открывают новые. Без
// предела go-redis держал бы до десяти соединений на ядро, а конвейеры брали
// бы ещё десять из своего пула сверх предела (П5-02). Соединения считает
// посредник: пока Redis заморожен и ни одна операция ещё не вышла по сроку,
// каждое принятое соединение открыто — закрыть его нечем.
func TestPoolStaysWithinMaxOpenConns(t *testing.T) {
	const (
		maxConns  = 4
		opTimeout = 2 * time.Second
	)
	dsn := requireDSN(t)
	px := newProxy(t, dsn)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })

	pr, err := NewPresence(PresenceOptions{
		DSN: px.dsn(), KeyPrefix: prefix, OpTimeout: opTimeout, MaxOpenConns: maxConns,
	})
	require.NoErrorf(t, err, "присутствие обязано собираться")
	t.Cleanup(func() { _ = pr.Close() })
	refs := []channel.Ref{{Private: parseID(t, "aa000000000000000000000000000001")}}
	require.NoErrorf(t, pr.Touch(t.Context(), "portal-a", refs), "отметка до заморозки обязана пройти")

	px.Freeze()
	before := px.accepted.Load()
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = pr.Touch(context.Background(), "portal-a", refs)
		}()
	}
	t.Cleanup(wg.Wait)

	// Выборка в первой половине срока операции: позже операции начнут
	// выходить по сроку и закрывать соединения, и новое соединение на месте
	// закрытого — не рост пула.
	peak := int64(0)
	for until := time.Now().Add(opTimeout / 2); time.Now().Before(until); {
		peak = max(peak, px.accepted.Load()-before)
		time.Sleep(5 * time.Millisecond) // выборка, а не ожидание события
	}
	assert.LessOrEqualf(t, peak, int64(maxConns),
		"пятьдесят ждущих операций открыли %d соединений разом при max_open_conns = %d", peak, maxConns)
}
