//go:build backends

package redis

import (
	"bytes"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Скрипт проверяет типы ключей до первой записи (см. commitSource,
// ADR-0040): индекс канала, занятый ключом чужого типа, отказывает партию
// целиком, а не посреди записей. Не записано ничего: ни тела соседнего
// сообщения, ни сдвига счётчика.
func TestCommitChecksKeysBeforeFirstWrite(t *testing.T) {
	st := openStress(t, StoreOptions{})
	raw := rawClient(t)
	good, bad := commitRef(t, "aa000000000000000000000000000001"), commitRef(t, "bb000000000000000000000000000002")
	require.NoErrorf(t, raw.Set(t.Context(), st.indexKey("portal", indexKey{id: bad.Private}), "мусор", 0).Err(),
		"чужой ключ на месте индекса обязан класться")

	_, err := st.Commit(t.Context(), "portal", []push.Draft{commitDraft("первое", good), commitDraft("второе", bad)})

	require.Errorf(t, err, "партия с индексом чужого типа обязана отказать")
	assert.Containsf(t, err.Error(), "BSPUSH-REFUSED", "отказ обязан прийти от проверки, а не от записи: %v", err)
	require.NotErrorIsf(t, err, push.ErrUncertain, "отказ проверки — определённый: %v", err)
	got, err := st.Since(t.Context(), "portal", []channel.Ref{good}, protocol.MessageID{})
	require.NoErrorf(t, err, "история обязана читаться")
	assert.Emptyf(t, got, "сосед по отказавшей партии не записан")
	bodies, err := raw.Keys(t.Context(), st.bodyKey("portal", "*")).Result()
	require.NoErrorf(t, err, "ключи тел обязаны перечисляться")
	assert.Emptyf(t, bodies, "отказавшая партия не оставляет ни одного тела")
	ids, err := st.Commit(t.Context(), "portal", []push.Draft{commitDraft("следом", good)})
	require.NoErrorf(t, err, "следующая партия обязана проходить")
	assert.Equalf(t, uint64(1), ids[0].Counter(), "отказавшая проверку партия не сдвигает счётчик: выдано %s", ids[0])
}

// Остаточный случай (ADR-0040): скрипт оборвался после первых записей. Redis 7
// так не обрывается, поэтому обрыв подставлен в копию скрипта. Ответ —
// определённый отказ с меткой BSPUSH-PARTIAL: mid партии сгорели вместе со
// строкой счётчика, а повтор сообщений по одному, как его делает ядро,
// получает новые mid, большие сгоревших, без повторов и в прежнем порядке.
// Недописанное начало партии остаётся в истории под сгоревшими mid и со
// сроком, и докачка отдаёт его копией.
func TestCommitBrokenMidScriptBurnsIDsAndRetryKeepsOrder(t *testing.T) {
	st := openStress(t, StoreOptions{})
	ref := commitRef(t, "aa000000000000000000000000000001")
	healthy := st.commit
	broken := strings.Replace(commitSource, "-- [шов теста: обрыв посреди записей]",
		"error({err = 'OOM command not allowed (имитация обрыва)'})", 1)
	require.NotEqualf(t, commitSource, broken, "шов обрыва обязан найтись в скрипте")
	st.commit = goredis.NewScript(broken)

	drafts := []push.Draft{commitDraft("a", ref), commitDraft("b", ref), commitDraft("c", ref)}
	_, err := st.Commit(t.Context(), "portal", drafts)
	require.Errorf(t, err, "оборванный скрипт обязан отказать")
	assert.Containsf(t, err.Error(), "BSPUSH-PARTIAL", "обрыв после записей обязан называться частичным: %v", err)
	require.NotErrorIsf(t, err, push.ErrUncertain, "ответ Redis — не потерянный ответ: %v", err)

	st.commit = healthy
	var retried []protocol.MessageID
	for _, d := range drafts {
		ids, rerr := st.Commit(t.Context(), "portal", []push.Draft{d})
		require.NoErrorf(t, rerr, "повтор сообщения %q обязан проходить", d.Message.GetBody())
		retried = append(retried, ids[0])
	}
	for i, id := range retried {
		assert.Greaterf(t, id.Counter(), uint64(len(drafts)),
			"повтор обязан получить mid за сгоревшими: %q получил %s", drafts[i].Message.GetBody(), id)
		if i > 0 {
			assert.Positivef(t, id.Compare(retried[i-1]), "повтор сохраняет порядок партии: %s после %s", id, retried[i-1])
		}
	}

	got, err := st.Since(t.Context(), "portal", []channel.Ref{ref}, protocol.MessageID{})
	require.NoErrorf(t, err, "история обязана читаться")
	var history []string
	seen := map[string]bool{}
	for i, m := range got {
		history = append(history, m.GetBody())
		assert.Falsef(t, seen[string(m.GetId())], "mid %x в истории дважды", m.GetId())
		seen[string(m.GetId())] = true
		if i > 0 {
			assert.Positivef(t, bytes.Compare(m.GetId(), got[i-1].GetId()), "история идёт по возрастанию mid")
		}
	}
	assert.Equalf(t, []string{"a", "a", "b", "c"}, history,
		"в истории — недописанное начало под сгоревшим mid и все повторённые сообщения")
	ttl, err := rawClient(t).TTL(t.Context(), st.indexKey("portal", indexKey{id: ref.Private})).Result()
	require.NoErrorf(t, err, "срок индекса обязан читаться")
	assert.Positivef(t, ttl, "индекс, записанный оборванным скриптом, обязан получить срок уборщика")
}

// Второй прогон того же вызова получает ответ первого по метке вызова и
// ничего не пишет: иначе партия получила бы новые mid, а в истории осталась бы
// её копия. Такой повтор скрипт партии получил бы от go-redis, если отключение
// повтора (ADR-0059) перестанет работать (см. commitSource).
func TestCommitRepeatedCallReturnsFirstAnswer(t *testing.T) {
	st := openStress(t, StoreOptions{})
	ref := commitRef(t, "aa000000000000000000000000000001")
	keys, args, err := st.commitArgs("portal", []push.Draft{commitDraft("один раз", ref), commitDraft("и ещё", ref)})
	require.NoErrorf(t, err, "аргументы партии обязаны собираться")

	first, err := st.commit.Run(t.Context(), st.client, keys, args...).Result()
	require.NoErrorf(t, err, "первый прогон обязан проходить")
	again, err := st.commit.Run(t.Context(), st.client, keys, args...).Result()
	require.NoErrorf(t, err, "повтор вызова обязан проходить")

	assert.Equalf(t, first, again, "повтор вызова обязан получить ответ первого прогона")
	got, err := st.Since(t.Context(), "portal", []channel.Ref{ref}, protocol.MessageID{})
	require.NoErrorf(t, err, "история обязана читаться")
	assert.Lenf(t, got, 2, "повтор вызова не пишет партию второй раз")
	next, err := st.Commit(t.Context(), "portal", []push.Draft{commitDraft("следом", ref)})
	require.NoErrorf(t, err, "следующая партия обязана проходить")
	assert.Equalf(t, uint64(3), next[0].Counter(), "повтор вызова не сдвигает счётчик: выдано %s", next[0])
}

// У ключей проставляется срок, хотя о протухании судят часы драйвера: TTL
// убирает за процессом, который сборку мусора не выполнял. Срок виден только
// по самим ключам.
func TestCommitSetsJanitorTTL(t *testing.T) {
	clock := &fixedClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	st := openStress(t, StoreOptions{Now: clock.Now, MessageTTL: 4 * time.Hour, ChannelTTL: 3 * time.Hour})
	ref := commitRef(t, "aa000000000000000000000000000001")

	ids, err := st.Commit(t.Context(), "portal", []push.Draft{commitDraft("тело", ref)})
	require.NoErrorf(t, err, "партия обязана проходить")

	client := rawClient(t)
	bodyTTL, err := client.TTL(t.Context(), st.bodyKey("portal", ids[0].String())).Result()
	require.NoError(t, err)
	// Секунда свежего счётчика — на секунду вперёд часов (FR-32, см.
	// push.Store.Commit): срок тела отсчитывается от неё.
	assert.InDeltaf(t, (time.Hour + time.Second).Seconds(), bodyTTL.Seconds(), 5,
		"срок ключа тела обязан совпадать с его expiry от секунды mid: получено %s", bodyTTL)
	indexTTL, err := client.TTL(t.Context(), st.indexKey("portal", indexKey{id: ref.Private})).Result()
	require.NoError(t, err)
	assert.InDeltaf(t, (3 * time.Hour).Seconds(), indexTTL.Seconds(), 5,
		"срок ключа индекса обязан продлеваться на channel_ttl при каждой записи (ADR-0008): получено %s", indexTTL)
	// Реестры сборщика мусора переживают всё, что в них записано, и уходят
	// сами, если сборщик до них больше не дойдёт (ADR-0082).
	for _, key := range []string{st.bodyRegistryKey("portal"), st.channelRegistryKey("portal"), st.tenantsKey()} {
		ttl, err := client.TTL(t.Context(), key).Result()
		require.NoError(t, err)
		want := 4*time.Hour + registrySlack
		if key == st.tenantsKey() {
			want += enlistInterval
		}
		assert.InDeltaf(t, want.Seconds(), ttl.Seconds(), 5,
			"срок реестра %q — наибольший горизонт с запасом: получено %s", key, ttl)
	}
}

// commitDraft — черновик партии со сроком в час.
func commitDraft(body string, rcpt ...channel.Ref) push.Draft {
	return push.Draft{Message: &pb.OutgoingMessage{Body: body, Expiry: 3600}, Rcpt: rcpt}
}

// commitRef — приватный канал.
func commitRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Private: id}
}

// Предел шестнадцати цифр (ADR-0020) у Redis точный: последнее значение
// счётчика выдаётся, а партия за пределом отказывает до первой записи и ничего
// не пишет. Числа Lua — double, и у этой границы они неточны: 9999999999999999
// округляется до 1e16, а скрипт писал бы тела с семнадцатизначным mid
// (см. commitSource).
func TestCommitIssuesLastCounterValueExactly(t *testing.T) {
	st := openStress(t, StoreOptions{})
	raw := rawClient(t)
	ref := commitRef(t, "aa000000000000000000000000000001")
	_, err := st.Commit(t.Context(), "portal", []push.Draft{commitDraft("заводит счётчик", ref)})
	require.NoErrorf(t, err, "первая партия обязана заводить счётчик")
	require.NoErrorf(t, raw.HSet(t.Context(), st.counterKey("portal"), "n", "9999999999999998").Err(),
		"счётчик обязан подводиться к пределу")

	_, err = st.Commit(t.Context(), "portal", []push.Draft{commitDraft("a", ref), commitDraft("b", ref)})
	require.Errorf(t, err, "партия, не помещающаяся в остаток счётчика, обязана отказать")
	assert.Containsf(t, err.Error(), "BSPUSH-REFUSED", "отказ — до первой записи: %v", err)
	require.NotErrorIsf(t, err, push.ErrUncertain, "отказ проверки — определённый: %v", err)
	n, err := raw.HGet(t.Context(), st.counterKey("portal"), "n").Result()
	require.NoError(t, err)
	assert.Equalf(t, "9999999999999998", n, "отказавшая партия счётчик не сдвигает")

	last, err := st.Commit(t.Context(), "portal", []push.Draft{commitDraft("последнее", ref)})
	require.NoErrorf(t, err, "последнее представимое значение счётчика обязано выдаваться")
	assert.Equalf(t, uint64(9999999999999999), last[0].Counter(), "предельное значение — шестнадцать девяток")

	_, err = st.Commit(t.Context(), "portal", []push.Draft{commitDraft("за пределом", ref)})
	require.Errorf(t, err, "выдача за пределом обязана отказывать")
	assert.Containsf(t, err.Error(), "BSPUSH-REFUSED", "отказ за пределом — до первой записи: %v", err)
}

// Ноль — каноническое целое: счётчик «0» выдаёт дальше с единицы.
func TestCommitAcceptsZeroCounter(t *testing.T) {
	st := openStress(t, StoreOptions{KeyPrefix: testPrefix(t)})
	raw := rawClient(t)
	require.NoError(t, raw.HSet(t.Context(), st.counterKey("portal"), "s", "1000000000", "n", "0").Err())

	ids, err := st.Commit(
		t.Context(),
		"portal",
		[]push.Draft{commitDraft("m", commitRef(t, "aa000000000000000000000000000001"))},
	)

	require.NoErrorf(t, err, "счётчик «0» обязан выдавать")
	assert.Equalf(t, uint64(1), ids[0].Counter(), "за нулём — единица: выдано %s", ids[0])
}

// Счётчик не канонического целого вида испорчен: отказ идёт до первой записи
// и ничего не меняет. tonumber Lua принял бы «1.5», «1e3» и «007», а HINCRBY
// отказал бы на них после записи секунды, посреди скрипта (см. commitSource).
// Секунда тоже каноническое целое не длиннее десяти цифр: иначе её молча
// перезаписали бы часы или mid вышел бы длиннее 26 цифр.
func TestCommitRefusesMalformedCounterBeforeWriting(t *testing.T) {
	for _, bad := range []map[string]string{
		{"s": "1000000000", "n": "1.5"},
		{"s": "1000000000", "n": "1e3"},
		{"s": "1000000000", "n": "-5"},
		{"s": "1000000000", "n": " 7"},
		{"s": "1000000000", "n": "007"},
		{"s": "1000000000", "n": "00"},
		{"s": "1.5", "n": "7"},
		{"s": "01000000000", "n": "7"},
		{"s": "10000000000", "n": "7"},
	} {
		t.Run(bad["s"]+"/"+bad["n"], func(t *testing.T) {
			st := openStress(t, StoreOptions{KeyPrefix: testPrefix(t)})
			raw := rawClient(t)
			key := st.counterKey("portal")
			require.NoError(t, raw.HSet(t.Context(), key, bad).Err())

			_, err := st.Commit(
				t.Context(),
				"portal",
				[]push.Draft{commitDraft("m", commitRef(t, "aa000000000000000000000000000001"))},
			)

			require.Errorf(t, err, "испорченный счётчик %v обязан отказывать", bad)
			assert.Containsf(t, err.Error(), "BSPUSH-REFUSED", "отказ — до первой записи: %v", err)
			got, err := raw.HGetAll(t.Context(), key).Result()
			require.NoError(t, err)
			assert.Equalf(t, bad, got, "испорченный счётчик остаётся как был")
		})
	}
}
