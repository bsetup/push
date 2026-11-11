//go:build backends

package redis

import (
	"context"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storestress"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

// Проверки Store поверх живого Redis из аудита П5 (docs/plans/02-audit.md):
// конкуренция клиентов, очистка и вытеснение ключа счётчика, гонка сборщика
// мусора с записью. Тесты, доказывающие ещё не исправленный дефект,
// пропускаются с номером шага, который его закрывает.

func openStress(t *testing.T, o StoreOptions) *Store {
	t.Helper()
	if o.DSN == "" {
		o.DSN = requireDSN(t)
	}
	if o.KeyPrefix == "" {
		o.KeyPrefix = testPrefix(t)
	}
	st, err := NewStore(t.Context(), o)
	require.NoErrorf(t, err, "хранилище redis обязано собираться")
	prefix := o.KeyPrefix
	t.Cleanup(func() { dropKeys(t, prefix) })
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// Два клиента одного префикса выдают mid без повторов и в порядке счётчика:
// секунда и счётчик берутся одним скриптом на сервере (ADR-0002).
func TestTwoClientsIssueOrderedIDs(t *testing.T) {
	a := openStress(t, StoreOptions{})
	b := openStress(t, StoreOptions{})

	storestress.ConcurrentCommit(t, []storestress.Store{a, b}, "portal", 8, 150)
}

// Партии двух клиентов одного префикса видны читателю третьего целиком и по
// порядку mid: скрипт партии Redis исполняет целиком, не перемежая его
// командами соседа (ADR-0040).
func TestPartitionsOfTwoClientsAreVisibleAsWhole(t *testing.T) {
	prefix := testPrefix(t)
	a := openStress(t, StoreOptions{KeyPrefix: prefix})
	b := openStress(t, StoreOptions{KeyPrefix: prefix})
	reader := openStress(t, StoreOptions{KeyPrefix: prefix})
	storestress.VisibleAcrossPools(t, []storestress.Store{a, b}, reader, "portal")
}

// Очистка ключа счётчика в ту же секунду, что и последняя выдача, не даёт mid
// меньше уже выданного (FR-32). На коде до шага 21 счётчик заводится заново с
// единицы в текущей секунде (П5-06); теперь — на секунду вперёд. Счётчик, сам
// заведённый в ту же секунду, что и очистка, от неё не защищает, поэтому
// каждый раунд сначала ждёт, пока часы сервера обгонят его первую секунду
// (ADR-0040).
func TestWipeInSameSecondNeverIssuesSmallerID(t *testing.T) {
	st := openStress(t, StoreOptions{})
	raw := rawClient(t)
	ref := storestress.RandomRef(t)
	for round := range 3 {
		last := storestress.PastFreshSecond(t, st, "portal", ref)
		for range 50 {
			id, err := storestress.Publish(t.Context(), st, "portal", "до очистки", 3600, ref)
			require.NoErrorf(t, err, "публикация обязана проходить")
			last = id
		}
		require.NoErrorf(t, raw.Del(t.Context(), st.counterKey("portal")).Err(), "ключ счётчика обязан удаляться")

		after, err := storestress.Publish(t.Context(), st, "portal", "после очистки", 3600, ref)
		require.NoErrorf(t, err, "публикация после очистки обязана проходить")
		assert.Positivef(t, after.Compare(last),
			"раунд %d: mid после очистки %s обязан быть больше уже выданного %s", round, after, last)
	}
}

// Сброс кеша скриптов на сервере (SCRIPT FLUSH, перезапуск Redis) не ломает
// партии: драйвер обязан загрузить скрипт заново, а не отказывать.
func TestCommitSurvivesScriptFlush(t *testing.T) {
	st := openStress(t, StoreOptions{})
	_, err := storestress.Publish(t.Context(), st, "portal", "m", 0)
	require.NoErrorf(t, err, "первая партия обязана загрузить скрипт")

	require.NoErrorf(t, rawClient(t).ScriptFlush(t.Context()).Err(), "кеш скриптов обязан сбрасываться")

	_, err = storestress.Publish(t.Context(), st, "portal", "m", 0)
	assert.NoErrorf(t, err, "партия после SCRIPT FLUSH обязана проходить")
}

// Redis с политикой вытеснения allkeys-* выбрасывает ключ счётчика под
// давлением памяти, и mid начинают выдаваться заново с единицы — меньше уже
// разосланных (FR-32). Такой Redis обязан отвергаться при старте; на коде до
// шага 18 политика не проверяется вовсе (П5-05). Нужен отдельный инстанс:
// политику на общем тестовом Redis переключать нельзя, соседние пакеты
// работают с ним одновременно.
func TestStoreRefusesEvictingMaxmemoryPolicy(t *testing.T) {
	dsn := os.Getenv("TEST_REDIS_LRU_DSN")
	if dsn == "" {
		t.Skip("TEST_REDIS_LRU_DSN не задан: нужен Redis с maxmemory-policy allkeys-lru")
	}

	st, err := NewStore(t.Context(), StoreOptions{DSN: dsn, KeyPrefix: testPrefix(t)})
	if err == nil {
		err = st.Ping(t.Context())
		_ = st.Close()
	}

	require.Errorf(t, err, "Redis с политикой вытеснения allkeys-* обязан отвергаться при старте")
}

// Сборщик мусора, идущий одновременно с записью в каналы, молчавшие дольше
// channel_ttl, не уносит свежие сообщения. На коде до шага 18 проход читает
// индекс (ZRANGE) и удаляет его (DEL) двумя командами, и запись, попавшая
// между ними, исчезает вместе с индексом (П5-07: 14 свежих сообщений).
func TestCollectGarbageRaceKeepsFreshMessages(t *testing.T) {
	const channels = 20_000
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	clock := storestress.NewClock(t0)
	o := StoreOptions{KeyPrefix: testPrefix(t), Now: clock.Now, MessageTTL: 24 * time.Hour, ChannelTTL: time.Hour}
	gc := openStress(t, o)
	storestress.Fill(t, gc, "portal", channels, channels, 32, 86400, 0)
	clock.Set(t0.Add(2 * time.Hour))
	writer := openStress(t, o)

	order := rand.Perm(channels)
	ids := make([]protocol.MessageID, channels)
	start := make(chan struct{})
	var (
		wg      sync.WaitGroup
		next    atomic.Int64
		failed  atomic.Int64
		gcError error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		_, gcError = gc.CollectGarbage(context.Background())
	}()
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for {
				i := int(next.Add(1)) - 1
				if i >= channels {
					return
				}
				c := order[i]
				id, err := storestress.Publish(context.Background(), writer, "portal", "свежее", 86400, storestress.Ref(t, c))
				if err != nil {
					failed.Add(1)
				}
				ids[c] = id
			}
		}()
	}
	close(start)
	wg.Wait()
	require.NoErrorf(t, gcError, "сборка мусора обязана проходить")
	require.Zerof(t, failed.Load(), "запись свежих сообщений не должна отказывать")

	lost := 0
	for c := range channels {
		got, err := writer.Since(t.Context(), "portal", []channel.Ref{storestress.Ref(t, c)}, protocol.MessageID{})
		require.NoErrorf(t, err, "история канала обязана читаться")
		found := false
		for _, m := range got {
			found = found || string(m.GetId()) == string(ids[c].Bytes())
		}
		if !found {
			lost++
		}
	}
	assert.Zerof(t, lost, "сборка мусора параллельно с записью унесла %d свежих сообщений из %d", lost, channels)
}

// Запись, попавшая между выборкой молчащих индексов каналов и их удалением,
// не уносится вместе с индексом: удаление перепроверяет время последней записи
// в реестре и делает это атомарно, одним скриптом. На коде до шага 18 выборка
// (ZRANGE) и удаление (DEL) шли двумя командами, и свежее сообщение исчезало
// (П5-07). Здесь гонка поставлена точкой остановки, а не нагрузкой.
func TestCollectGarbageRechecksActivityBeforeDropping(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	clock := storestress.NewClock(t0)
	o := StoreOptions{KeyPrefix: testPrefix(t), Now: clock.Now, MessageTTL: 24 * time.Hour, ChannelTTL: time.Hour}
	gc := openStress(t, o)
	writer := openStress(t, o)
	stale, quiet := storestress.Ref(t, 1), storestress.Ref(t, 2)
	_, err := storestress.Publish(t.Context(), writer, "portal", "старое", 86400, stale)
	require.NoErrorf(t, err, "старое сообщение обязано записываться")
	_, err = storestress.Publish(t.Context(), writer, "portal", "старое тихое", 86400, quiet)
	require.NoErrorf(t, err, "старое сообщение обязано записываться")
	clock.Set(t0.Add(2 * time.Hour))

	var fresh protocol.MessageID
	gc.gcPause = func(keys []string) {
		require.Lenf(t, keys, 2, "в выборку обязаны попасть оба молчащих канала: %v", keys)
		fresh, err = storestress.Publish(context.Background(), writer, "portal", "свежее", 86400, stale)
		require.NoErrorf(t, err, "свежее сообщение обязано записываться")
	}
	_, err = gc.CollectGarbage(t.Context())
	require.NoErrorf(t, err, "сборка мусора обязана проходить")

	got, err := writer.Since(t.Context(), "portal", []channel.Ref{stale}, protocol.MessageID{})
	require.NoErrorf(t, err, "история канала обязана читаться")
	bodies := make([]string, 0, len(got))
	for _, m := range got {
		bodies = append(bodies, m.GetBody())
	}
	assert.Containsf(
		t,
		bodies,
		"свежее",
		"сообщение %s, записанное между выборкой и удалением, обязано уцелеть: %v",
		fresh,
		bodies,
	)
	left, err := writer.Since(t.Context(), "portal", []channel.Ref{quiet}, protocol.MessageID{})
	require.NoErrorf(t, err, "история канала обязана читаться")
	assert.Emptyf(t, left, "индекс канала, так и молчавшего дольше channel_ttl, обязан уйти целиком")
}

// Многобайтное тело в мегабайт — как есть: Redis хранит байты, а не строки.
func TestMultibyteBodyRoundTrips(t *testing.T) {
	st := openStress(t, StoreOptions{})
	body := strings.Repeat("😀", (1<<20)/4)
	ref := storestress.RandomRef(t)

	_, err := storestress.Publish(t.Context(), st, "portal", body, 3600, ref)
	require.NoErrorf(t, err, "мегабайтное тело обязано записываться")
	got, err := st.Since(t.Context(), "portal", []channel.Ref{ref}, protocol.MessageID{})

	require.NoErrorf(t, err, "история обязана читаться")
	require.Lenf(t, got, 1, "в истории канала ровно одно сообщение")
	// Тело в мегабайт: Equalf при расхождении напечатал бы обе стороны целиком.
	assert.Truef( //nolint:testifylint // compares: тело в мегабайт, см. строку выше
		t,
		got[0].GetBody() == body,
		"тело обязано вернуться без изменений",
	)
}

// Сборщик мусора на крупной истории удаляет ровно протухшую половину, а
// активный канал сохраняет свежую (ADR-0008).
func TestCollectGarbageOnLargeHistory(t *testing.T) {
	const n, channels = 20_000, 1_000
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	clock := storestress.NewClock(t0)
	st := openStress(t, StoreOptions{Now: clock.Now, MessageTTL: 24 * time.Hour, ChannelTTL: 24 * time.Hour})
	storestress.Fill(t, st, "portal", n/2, channels, 16, 86400, 0)
	clock.Set(t0.Add(20 * time.Hour))
	storestress.Fill(t, st, "portal", n/2, channels, 16, 86400, 0)
	clock.Set(t0.Add(25 * time.Hour))

	removed, err := st.CollectGarbage(t.Context())

	require.NoErrorf(t, err, "сборка мусора обязана проходить")
	assert.Equalf(t, n/2, removed, "сборщик обязан удалить ровно протухшую половину истории")
	got, err := st.Since(t.Context(), "portal", []channel.Ref{storestress.Ref(t, 1)}, protocol.MessageID{})
	require.NoErrorf(t, err, "история активного канала обязана читаться")
	assert.Lenf(t, got, n/2/channels, "у активного канала обязана уцелеть свежая половина истории")
}
