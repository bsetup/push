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

// go-redis повторяет команду, если соединение оборвалось или ответ не пришёл в
// свой срок, — скрипт мог уже отработать. Повтор того же вызова получает ответ
// первого прогона по метке вызова и ничего не пишет второй раз: иначе партия
// получила бы новые mid, а в истории осталась бы её копия.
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
