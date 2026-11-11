//go:build backends

package redis

import (
	"errors"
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

// Ошибка в середине скрипта Redis не откатывает сделанное, поэтому всё, что
// может отказать по данным, скрипт проверяет до первой записи (ADR-0040).
// Индекс канала, занятый ключом чужого типа, — ZADD на нём отказал бы
// посреди партии; проверка типов отказывает раньше, и не записано ничего: ни
// тела соседнего сообщения, ни сдвига счётчика.
func TestCommitChecksKeysBeforeFirstWrite(t *testing.T) {
	st := openStress(t, StoreOptions{})
	raw := rawClient(t)
	good, bad := commitRef(t, "aa000000000000000000000000000001"), commitRef(t, "bb000000000000000000000000000002")
	require.NoErrorf(t, raw.Set(t.Context(), st.indexKey("portal", indexKey{id: bad.Private}), "мусор", 0).Err(),
		"чужой ключ на месте индекса обязан класться")

	_, err := st.Commit(t.Context(), "portal", []push.Draft{commitDraft("первое", good), commitDraft("второе", bad)})

	require.Errorf(t, err, "партия с индексом чужого типа обязана отказать")
	assert.Containsf(t, err.Error(), "BSPUSH-REFUSED", "отказ обязан прийти от проверки, а не от записи: %v", err)
	assert.Falsef(t, errors.Is(err, push.ErrUncertain), "отказ проверки — определённый: %v", err)
	got, err := st.Since(t.Context(), "portal", []channel.Ref{good}, protocol.MessageID{})
	require.NoErrorf(t, err, "история обязана читаться")
	assert.Emptyf(t, got, "сосед по отказавшей партии не записан")
	bodies, err := raw.Keys(t.Context(), st.prefix+":msg:*").Result()
	require.NoErrorf(t, err, "ключи тел обязаны перечисляться")
	assert.Emptyf(t, bodies, "отказавшая партия не оставляет ни одного тела")
	ids, err := st.Commit(t.Context(), "portal", []push.Draft{commitDraft("следом", good)})
	require.NoErrorf(t, err, "следующая партия обязана проходить")
	assert.Equalf(t, uint64(1), ids[0].Counter(), "отказавшая проверку партия не сдвигает счётчик: выдано %s", ids[0])
}

// Остаточный случай (ADR-0040): скрипт оборвался после первых записей. Redis
// 7 так не обрывается ни по памяти — проверка maxmemory стоит только перед
// первой записью скрипта, — ни по данным — их проверяют до неё, — поэтому обрыв
// здесь подставлен в копию скрипта. Ответ — определённый отказ с меткой
// BSPUSH-PARTIAL: mid партии сгорели вместе со строкой счётчика, и повтор
// сообщений по одному, как его делает ядро, получает новые mid — бо́льшие
// сгоревших, без повторов и в прежнем порядке. Недописанное начало партии
// остаётся в истории под сгоревшими mid и со сроком: клиент, докачивающий
// историю, увидит его копией.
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
	assert.Falsef(t, errors.Is(err, push.ErrUncertain), "ответ Redis — не потерянный ответ: %v", err)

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
			assert.Positivef(t, strings.Compare(string(m.GetId()), string(got[i-1].GetId())), "история идёт по возрастанию mid")
		}
	}
	assert.Equalf(t, []string{"a", "a", "b", "c"}, history,
		"в истории — недописанное начало под сгоревшим mid и все повторённые сообщения")
	ttl, err := rawClient(t).TTL(t.Context(), st.indexKey("portal", indexKey{id: ref.Private})).Result()
	require.NoErrorf(t, err, "срок индекса обязан читаться")
	assert.Positivef(t, ttl, "индекс, записанный оборванным скриптом, обязан получить срок уборщика")
}

// Второй прогон того же вызова — повтор, который скрипт партии мог бы получить
// от go-redis, если отключение повтора (ADR-0059) перестанет работать, —
// получает ответ первого прогона по метке вызова и ничего не пишет второй
// раз: иначе партия получила бы новые mid, а в истории осталась бы её копия.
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

// Срок у ключей проставляется, хотя судит о протухании драйвер по своим
// часам: TTL здесь уборщик — он подчищает за процессом, который сборку мусора
// не выполнил ни разу. Увидеть это можно только по самим ключам.
func TestCommitSetsJanitorTTL(t *testing.T) {
	clock := &fixedClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	st := openStress(t, StoreOptions{Now: clock.Now, MessageTTL: 4 * time.Hour, ChannelTTL: 3 * time.Hour})
	ref := commitRef(t, "aa000000000000000000000000000001")

	ids, err := st.Commit(t.Context(), "portal", []push.Draft{commitDraft("тело", ref)})
	require.NoErrorf(t, err, "партия обязана проходить")

	client := rawClient(t)
	bodyTTL, err := client.TTL(t.Context(), st.bodyKey("portal", ids[0].String())).Result()
	require.NoError(t, err)
	// Секунда свежего счётчика — на секунду вперёд часов (П5-06): срок тела
	// отсчитывается от неё.
	assert.InDeltaf(t, (time.Hour + time.Second).Seconds(), bodyTTL.Seconds(), 5,
		"срок ключа тела обязан совпадать с его expiry от секунды mid: получено %s", bodyTTL)
	indexTTL, err := client.TTL(t.Context(), st.indexKey("portal", indexKey{id: ref.Private})).Result()
	require.NoError(t, err)
	assert.InDeltaf(t, (3 * time.Hour).Seconds(), indexTTL.Seconds(), 5,
		"срок ключа индекса обязан продлеваться на channel_ttl при каждой записи (ADR-0008): получено %s", indexTTL)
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
// счётчика выдаётся, партия за пределом отказывает до первой записи и ничего
// не пишет. Числа Lua — double, и сравнение в них у этой границы ошибалось:
// 9999999999999999 — это 1e16, и скрипт писал тела с семнадцатизначным mid.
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
	assert.Falsef(t, errors.Is(err, push.ErrUncertain), "отказ проверки — определённый: %v", err)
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

// Ноль — каноническое целое, а не ведущий нуль: счётчик, сброшенный в «0»,
// выдаёт дальше с единицы.
func TestCommitAcceptsZeroCounter(t *testing.T) {
	st := openStress(t, StoreOptions{KeyPrefix: testPrefix(t)})
	raw := rawClient(t)
	require.NoError(t, raw.HSet(t.Context(), st.counterKey("portal"), "s", "1000000000", "n", "0").Err())

	ids, err := st.Commit(t.Context(), "portal", []push.Draft{commitDraft("m", commitRef(t, "aa000000000000000000000000000001"))})

	require.NoErrorf(t, err, "счётчик «0» обязан выдавать")
	assert.Equalf(t, uint64(1), ids[0].Counter(), "за нулём — единица: выдано %s", ids[0])
}

// Счётчик не целого вида — испорченный счётчик: отказ до первой записи, без
// единого изменения. tonumber Lua принял бы «1.5», «1e3» и «007», а HINCRBY
// отказал бы на них уже после записи секунды — посреди скрипта: целое Redis
// разбирает только в каноническом виде, без ведущих нулей. Секунда тоже
// обязана быть каноническим целым не длиннее десяти цифр: иначе она молча
// перезаписалась бы часами или дала бы mid длиннее 26 цифр.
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

			_, err := st.Commit(t.Context(), "portal", []push.Draft{commitDraft("m", commitRef(t, "aa000000000000000000000000000001"))})

			require.Errorf(t, err, "испорченный счётчик %v обязан отказывать", bad)
			assert.Containsf(t, err.Error(), "BSPUSH-REFUSED", "отказ — до первой записи: %v", err)
			got, err := raw.HGetAll(t.Context(), key).Result()
			require.NoError(t, err)
			assert.Equalf(t, bad, got, "испорченный счётчик остаётся как был")
		})
	}
}
