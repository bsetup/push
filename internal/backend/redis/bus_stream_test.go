package redis

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Решения о потоке шины проверяются без сервера Redis: страница XRANGE здесь
// — срез записей, какой вернул бы go-redis (ADR-0080). Живой поток — в
// bus_resume_test.go (тег backends).

const streamOwn = "host-b-1-b"

// Непрерывность доказывает только сама позиция в начале страницы: обрезка
// снимает голову потока, и пока позиция на месте, всё за ней тоже. Пустая
// страница или страница, начатая с другой записи, — позиция пропала, и записи
// за ней могли пропасть вместе с ней. Другая запись — и та, что лишь носит ID
// позиции: поток, заведённый заново после потери данных по отстающим часам
// Redis, выдаёт прежние ID.
func TestStreamContinuityIsProvenByPositionItself(t *testing.T) {
	cases := map[string]struct {
		page  []goredis.XMessage
		ok    bool
		after []string
	}{
		"поток пуст: стёрт или Redis поднялся без данных":    {page: nil},
		"позиция обрезана: страница начата с поздней записи": {page: []goredis.XMessage{anchorAt("1-5")}},
		"ID позиции на месте, а запись другая: поток заведён заново": {
			page: []goredis.XMessage{envelopeAt(t, "1-1", "host-a-1-a", "в новом потоке"), anchorAt("1-2")},
		},
		"позиция на месте, за ней ничего": {
			page: []goredis.XMessage{anchorAt("1-1")}, ok: true, after: []string{},
		},
		"позиция на месте, за ней записи": {
			page: []goredis.XMessage{anchorAt("1-1"), anchorAt("1-2"), anchorAt("2-0")}, ok: true,
			after: []string{"1-2", "2-0"},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			after, ok := continues(positionOf(anchorAt("1-1")), c.page)
			require.Equalf(t, c.ok, ok, "непрерывность от позиции 1-1 по странице %v", ids(c.page))
			if ok {
				assert.Equalf(t, c.after, ids(after), "за позицией — записи страницы после неё, по порядку")
			}
		})
	}
}

// Дочитывание берёт в пачку только чужие конверты в порядке потока: якоря и
// собственные конверты процесса пропускаются (FR-38), неразборчивая запись —
// отказом для журнала, а позиция идёт по каждой разобранной записи, какой бы
// она ни была. Страница короче полной — поток дочитан.
func TestStreamBacklogTakesForeignEnvelopesInOrder(t *testing.T) {
	bl := &backlog{origin: streamOwn, limit: replayLimit{envelopes: 10, bytes: 1 << 20}}
	page := []goredis.XMessage{
		anchorAt("1-1"),
		envelopeAt(t, "1-2", "host-a-1-a", "первое"),
		anchorAt("1-3"),
		envelopeAt(t, "1-4", streamOwn, "своё"),
		{ID: "1-5", Values: map[string]any{fieldEnvelope: "не конверт вовсе"}},
		{ID: "1-6", Values: map[string]any{"чужое поле": "чужое значение"}},
		envelopeAt(t, "1-7", "host-c-1-c", "второе"),
	}

	next, verdict, bad := bl.take(positionOf(page[0]), page)

	assert.Equalf(t, pageEnd, verdict, "страница короче полной — поток дочитан")
	assert.Equalf(t, positionOf(page[len(page)-1]), next, "позиция — последняя разобранная запись страницы")
	assert.Equalf(t, []string{"первое", "второе"}, bodies(bl.envs),
		"в пачке — чужие конверты в порядке потока, без якорей и собственных (FR-38)")
	require.Lenf(t, bad, 2, "каждая неразборчивая запись — отказ для журнала (NFR-13): %v", bad)
	assert.Containsf(t, bad[0].Error(), "1-5", "отказ называет запись: %v", bad[0])
	assert.Containsf(t, bad[1].Error(), "1-6", "отказ называет запись: %v", bad[1])
}

// Полная страница — за ней может быть ещё, и дочитывание идёт дальше от её
// последней записи; позиция, которой нет в начале страницы, — Resync.
func TestStreamBacklogPagesAndLosesPosition(t *testing.T) {
	bl := &backlog{origin: streamOwn, limit: replayLimit{envelopes: readCount * 2, bytes: 1 << 30}}
	page := []goredis.XMessage{anchorAt("1-0")}
	for i := 1; i <= readCount; i++ {
		page = append(page, envelopeAt(t, fmt.Sprintf("1-%d", i), "host-a-1-a", strconv.Itoa(i)))
	}

	next, verdict, _ := bl.take(positionOf(page[0]), page)
	assert.Equalf(t, pageMore, verdict, "полная страница (%d записей за позицией) — дочитывание продолжается", readCount)
	assert.Equalf(t, fmt.Sprintf("1-%d", readCount), next.id, "следующая страница — от последней записи этой")

	_, verdict, _ = bl.take(next, page[:1])
	assert.Equalf(t, pageLost, verdict, "страница не начата с позиции — непрерывность не доказана")
	_, verdict, _ = bl.take(next, nil)
	assert.Equalf(t, pageLost, verdict, "пустая страница — позиции нет")
}

// Пачка больше потолка — Resync (ADR-0080, решение (е)): потолок по числу
// конвертов и по байтам, каждый сам по себе. Ровно потолок — ещё пачка;
// собственные конверты в счёт не идут.
func TestStreamBacklogCeiling(t *testing.T) {
	foreign := func(id, body string) goredis.XMessage { return envelopeAt(t, id, "host-a-1-a", body) }
	size := len(mustEncode(t, streamEnvelope("host-a-1-a", "ровно")))
	cases := map[string]struct {
		limit replayLimit
		page  []goredis.XMessage
		want  pageVerdict
	}{
		"конвертов ровно потолок": {
			limit: replayLimit{envelopes: 2, bytes: 1 << 20},
			page:  []goredis.XMessage{anchorAt("1-0"), foreign("1-1", "ровно"), foreign("1-2", "ровно")},
			want:  pageEnd,
		},
		"конвертов больше потолка": {
			limit: replayLimit{envelopes: 2, bytes: 1 << 20},
			page: []goredis.XMessage{
				anchorAt("1-0"), foreign("1-1", "ровно"), foreign("1-2", "ровно"), foreign("1-3", "ровно"),
			},
			want: pageOver,
		},
		"свои в счёт не идут": {
			limit: replayLimit{envelopes: 1, bytes: 1 << 20},
			page: []goredis.XMessage{
				anchorAt("1-0"), envelopeAt(t, "1-1", streamOwn, "своё"), foreign("1-2", "ровно"),
			},
			want: pageEnd,
		},
		"байт ровно потолок": {
			limit: replayLimit{envelopes: 10, bytes: 2 * size},
			page:  []goredis.XMessage{anchorAt("1-0"), foreign("1-1", "ровно"), foreign("1-2", "ровно")},
			want:  pageEnd,
		},
		"байт больше потолка": {
			limit: replayLimit{envelopes: 10, bytes: 2*size - 1},
			page:  []goredis.XMessage{anchorAt("1-0"), foreign("1-1", "ровно"), foreign("1-2", "ровно")},
			want:  pageOver,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			bl := &backlog{origin: streamOwn, limit: c.limit}
			_, verdict, _ := bl.take(positionOf(c.page[0]), c.page)
			assert.Equalf(t, c.want, verdict, "решение по странице %v при потолке %+v", ids(c.page), c.limit)
		})
	}
}

// Порог обрезки считается по часам Redis — от миллисекунд ID последней
// записи процесса — за вычетом срока хранения. Записей ещё не было или срок
// длиннее часов — порога нет.
func TestStreamTrimThresholdFollowsRedisClock(t *testing.T) {
	assert.Equalf(t, "1785239700000", trimBelow(1785240000000, 5*time.Minute),
		"порог — часы Redis минус срок хранения")
	assert.Emptyf(t, trimBelow(0, 5*time.Minute), "процесс ещё ничего не добавил в поток — порога нет")
	assert.Emptyf(t, trimBelow(1000, 5*time.Minute), "срок длиннее часов — порога нет")

	ms, ok := idMillis("1785240000000-7")
	assert.Truef(t, ok, "ID записи потока обязан разбираться")
	assert.Equalf(t, int64(1785240000000), ms, "часы — миллисекунды ID до дефиса")
	_, ok = idMillis("не ID")
	assert.Falsef(t, ok, "строка без дефиса — не ID записи потока")
}

// Нижняя граница bus.retention в config — потолок паузы переподключения
// драйвера (ADR-0080): процесс в разрыве возвращается к потоку через паузу, и
// при сроке короче потолка поток обрезал бы его позицию раньше. Граница
// объявлена в config ради отказа при старте, а паузу держит драйвер, и разъезд
// значений этот тест называет прямо. Умолчание драйвера — срок, который
// валидатор принял бы.
func TestMinBusRetentionIsReconnectCeiling(t *testing.T) {
	assert.Equalf(t, defaultReconnectMaxDelay, config.MinBusRetention,
		"нижняя граница bus.retention обязана совпадать с потолком паузы переподключения шины")
	assert.GreaterOrEqualf(t, defaultRetention, config.MinBusRetention,
		"умолчание срока хранения драйвера %s не может быть короче границы конфигурации %s",
		defaultRetention, config.MinBusRetention)
}

// anchorAt — якорь процесса в потоке под указанным ID.
func anchorAt(id string) goredis.XMessage {
	return goredis.XMessage{ID: id, Values: map[string]any{fieldAnchor: streamOwn}}
}

// envelopeAt — запись потока с конвертом издателя origin.
func envelopeAt(t *testing.T, id, origin, body string) goredis.XMessage {
	t.Helper()
	raw := mustEncode(t, streamEnvelope(origin, body))
	return goredis.XMessage{ID: id, Values: map[string]any{fieldEnvelope: string(raw)}}
}

func streamEnvelope(origin, body string) push.Envelope {
	return push.Envelope{
		Origin:  origin,
		Tenant:  "portal-a",
		Message: &pb.OutgoingMessage{Id: make([]byte, 13), Body: body, Expiry: 60},
	}
}

func ids(page []goredis.XMessage) []string {
	out := make([]string, 0, len(page))
	for _, m := range page {
		out = append(out, m.ID)
	}
	return out
}

// bodies — тела конвертов по порядку.
func bodies(envs []push.Envelope) []string {
	out := make([]string, 0, len(envs))
	for _, env := range envs {
		out = append(out, env.Message.GetBody())
	}
	return out
}
