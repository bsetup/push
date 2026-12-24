package storetest

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

// Докачка отдаёт накопленное строго после курсора и по возрастанию mid: сам
// курсор второй раз не приходит (FR-14, site/content/docs/compatibility/routes.md §1.5).
func testSinceAfterCursor(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())
	ref := privateRef(t, chanA)

	first := put(t, st, tenantA, "m1", dayExpiry, ref)
	put(t, st, tenantA, "m2", dayExpiry, ref)
	last := put(t, st, tenantA, "m3", dayExpiry, ref)

	all, err := st.Since(t.Context(), tenantA, []channel.Ref{ref}, protocol.MessageID{})
	require.NoErrorf(t, err, "выборка с нулевым курсором обязана проходить")
	assert.Equalf(t, []string{"m1", "m2", "m3"}, bodies(all),
		"нулевой курсор означает «с начала истории», порядок — по возрастанию mid")

	tail, err := st.Since(t.Context(), tenantA, []channel.Ref{ref}, first)
	require.NoError(t, err)
	assert.Equalf(t, []string{"m2", "m3"}, bodies(tail),
		"курсор %s не должен приходить клиенту повторно (FR-14)", first)

	empty, err := st.Since(t.Context(), tenantA, []channel.Ref{ref}, last)
	require.NoError(t, err)
	assert.Emptyf(t, empty, "после последнего сообщения докачивать нечего")

	require.Len(t, all, 3)
	assert.Equalf(t, first.Bytes(), all[0].GetId(), "идентификатор сообщения обязан вернуться дословно")
	assert.Equalf(
		t,
		uint32(first.Created().Unix()), //nolint:gosec // секунды mid помещаются в uint32 до 2106 года
		all[0].GetCreated(),
		"created обязан пережить хранение: это fixed32 в секундах, секунды mid",
	)
	assert.Equalf(t, dayExpiry, all[0].GetExpiry(), "expiry обязан пережить хранение")
}

// Докачка отдаёт не более 100 сообщений на ключ индекса и не более 200
// суммарно (FR-30). Оба предела зашиты в код и не настраиваются; отсекаются
// самые старые сообщения, потому что клиенту нужен свежий хвост.
func testSinceLimits(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())
	refA := privateRef(t, chanA)

	for i := 1; i <= 150; i++ {
		put(t, st, tenantA, fmt.Sprintf("a%03d", i), dayExpiry, refA)
	}

	got, err := st.Since(t.Context(), tenantA, []channel.Ref{refA}, protocol.MessageID{})
	require.NoError(t, err)
	require.Lenf(t, got, 100, "на один ключ индекса приходится не более 100 сообщений (FR-30)")
	assert.Equalf(t, "a051", got[0].GetBody(), "отсекается голова истории, а не хвост")
	assert.Equalf(t, "a150", got[99].GetBody(), "последнее сообщение канала обязано попасть в выдачу")

	refB := privateRef(t, chanB)
	refC := privateRef(t, chanPub)
	for i := 1; i <= 100; i++ {
		put(t, st, tenantA, fmt.Sprintf("b%03d", i), dayExpiry, refB)
	}
	for i := 1; i <= 100; i++ {
		put(t, st, tenantA, fmt.Sprintf("c%03d", i), dayExpiry, refC)
	}

	got, err = st.Since(t.Context(), tenantA, []channel.Ref{refA, refB, refC}, protocol.MessageID{})
	require.NoError(t, err)
	require.Lenf(t, got, 200, "суммарно по всем ключам — не более 200 сообщений (FR-30)")
	assert.Equalf(t, "b001", got[0].GetBody(),
		"общий срез оставляет 200 самых свежих: сотня канала A обязана вытесниться целиком")
	assert.Equalf(t, "c100", got[199].GetBody(), "последним остаётся самое свежее сообщение")
}

// Приватное и публичное пространства индекса независимы (push.Store).
// Публикация в публичный идентификатор докачивается только тому, кто этот
// идентификатор объявил в CHANNEL_ID; те же 16 байт в другом пространстве —
// другой ключ.
func testSinceNamespaces(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())

	put(t, st, tenantA, "private", dayExpiry, privateRef(t, chanA))
	put(t, st, tenantA, "public", dayExpiry, publicRef(t, chanPub))

	both, err := st.Since(t.Context(), tenantA, []channel.Ref{pairRef(t, chanA, chanPub)}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Equalf(t, []string{"private", "public"}, bodies(both),
		"подписка на канал с публичным псевдонимом читает оба пространства")

	onlyPrivate, err := st.Since(t.Context(), tenantA, []channel.Ref{privateRef(t, chanA)}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Equalf(t, []string{"private"}, bodies(onlyPrivate),
		"без объявленного публичного псевдонима публичная публикация не докачивается")

	onlyPublic, err := st.Since(t.Context(), tenantA, []channel.Ref{publicRef(t, chanPub)}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Equalf(t, []string{"public"}, bodies(onlyPublic), "публичный ключ отдаёт только публичную публикацию")

	crossed, err := st.Since(t.Context(), tenantA, []channel.Ref{publicRef(t, chanA)}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Emptyf(t, crossed,
		"те же 16 байт в публичном пространстве — другой ключ, приватная история через него не видна")
}

// Дедупликации в докачке нет: сообщение, адресованное двум каналам подписки,
// приходит по разу на каждый совпавший ключ индекса. Оригинал складывает
// выборки по ключам и режет общий хвост, не проверяя повторов
// (storages/redis.js:259-271, site/content/docs/compatibility/routes.md §1.5). Поведение видно
// клиенту, поэтому воспроизводится: «улучшение» здесь было бы отклонением от
// контракта.
func testSinceKeepsDuplicatesAcrossKeys(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())
	refA := privateRef(t, chanA)
	refB := privateRef(t, chanB)

	put(t, st, tenantA, "обоим", dayExpiry, refA, refB)

	got, err := st.Since(t.Context(), tenantA, []channel.Ref{refA, refB}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Equalf(t, []string{"обоим", "обоим"}, bodies(got),
		"подписчик обоих каналов получает сообщение дважды — ровно как у оригинала")

	single, err := st.Since(t.Context(), tenantA, []channel.Ref{refA}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Equalf(t, []string{"обоим"}, bodies(single), "по одному ключу сообщение приходит один раз")
}

// FR-43: tenant_id входит в ключи хранилища. Одинаковый CHANNEL_ID у двух
// арендаторов — две несвязанные истории.
func testTenantIsolation(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())
	ref := privateRef(t, chanA)

	theirs := put(t, st, tenantA, "письмо портала A", dayExpiry, ref)
	mine := put(t, st, tenantB, "письмо портала B", dayExpiry, ref)
	require.Equalf(
		t,
		theirs.String(),
		mine.String(),
		"счётчик у каждого арендатора свой (ADR-0002), поэтому первые mid обязаны совпасть — на этом и держится проверка ниже",
	)

	got, err := st.Since(t.Context(), tenantB, []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Equalf(t, []string{"письмо портала B"}, bodies(got),
		"арендатор %q обязан видеть только свою историю по каналу %s (FR-43)", tenantB, chanA)

	// Читаются обе стороны: mid у арендаторов совпадают, поэтому ключ тела
	// обязан нести арендатора. Иначе вторая запись затирает первую, и портал A
	// читает письмо портала B; со стороны B подмены не видно.
	got, err = st.Since(t.Context(), tenantA, []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Equalf(t, []string{"письмо портала A"}, bodies(got),
		"арендатор %q обязан читать своё тело сообщения, а не чужое с тем же mid (FR-43)", tenantA)

	last, err := st.LastID(t.Context(), tenantB, []channel.Ref{ref})
	require.NoError(t, err)
	assert.Equalf(t, mine.String(), last.String(), "последний mid считается в пределах арендатора")
}

// LastID — значение заголовка Last-Message-Id на таймауте long-polling:
// максимум по всем ключам подписки, нулевой идентификатор при пустой истории
// (site/content/docs/compatibility/routes.md §1.5).
func testLastID(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())
	refA := privateRef(t, chanA)
	refB := privateRef(t, chanB)

	empty, err := st.LastID(t.Context(), tenantA, []channel.Ref{refA})
	require.NoErrorf(t, err, "пустая история — не ошибка")
	assert.Truef(t, empty.IsZero(), "у канала без истории последний mid нулевой: получено %s", empty)

	inA := put(t, st, tenantA, "a", dayExpiry, refA)
	inB := put(t, st, tenantA, "b", dayExpiry, refB)

	onlyA, err := st.LastID(t.Context(), tenantA, []channel.Ref{refA})
	require.NoError(t, err)
	assert.Equalf(t, inA.String(), onlyA.String(), "последний mid канала A")

	both, err := st.LastID(t.Context(), tenantA, []channel.Ref{refA, refB})
	require.NoError(t, err)
	assert.Equalf(t, inB.String(), both.String(),
		"по нескольким ключам берётся максимум: %s против %s", inB, inA)

	none, err := st.LastID(t.Context(), tenantA, nil)
	require.NoErrorf(t, err, "подписка без каналов — не ошибка")
	assert.Truef(t, none.IsZero(), "без ключей максимума не существует")
}
