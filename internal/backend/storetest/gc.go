package storetest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

// FR-31 и ADR-0008. У сборщика мусора два горизонта, и различить их можно
// только когда они разные: channel_ttl — срок жизни индекса канала, который
// продлевается активностью, message_ttl — горизонт, за которым вычищаются
// отдельные записи. Оригинал не умел ни того ни другого: TTL индекса он не
// продлевал вовсе, и активный канал раз в сутки терял историю целиком.
func testCollectGarbage(t *testing.T, newStore Factory) {
	const fourHours = uint32(4 * 3600)

	clk := newClock()
	opts := clk.options()
	opts.MessageTTL = 4 * time.Hour
	opts.ChannelTTL = shortTTL
	st := newStore(t, opts)

	refA := privateRef(t, chanA)
	refB := privateRef(t, chanB)

	oldA := put(t, st, tenantA, "old-a", fourHours, refA)
	put(t, st, tenantA, "old-b", fourHours, refB)

	clk.Advance(90 * time.Minute)
	put(t, st, tenantA, "new-a", fourHours, refA)

	removed, err := st.CollectGarbage(t.Context())
	require.NoErrorf(t, err, "сборщик мусора обязан отработать")
	assert.Zerof(t, removed, "ни одно сообщение ещё не протухло — удалять тела рано")

	alive, err := st.Since(t.Context(), tenantA, []channel.Ref{refA}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Equalf(t, []string{"old-a", "new-a"}, bodies(alive),
		"канал с продолжающейся перепиской не теряет историю целиком (FR-31)")

	stale, err := st.Since(t.Context(), tenantA, []channel.Ref{refB}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Emptyf(t, stale, "индекс канала без активности дольше channel_ttl уходит целиком")

	lastB, err := st.LastID(t.Context(), tenantA, []channel.Ref{refB})
	require.NoError(t, err)
	assert.Truef(t, lastB.IsZero(), "у вычищенного канала не остаётся и последнего mid: получено %s", lastB)

	// Тело живёт ровно свой expiry: «old-a» протухает через четыре часа после
	// создания и исчезает из выдачи ещё до сборщика — ссылка в индексе
	// переживает тело, ровно как MGET оригинала пропускает истёкшие ключи.
	clk.Advance(3 * time.Hour)
	put(t, st, tenantA, "newer-a", fourHours, refA)

	afterExpiry, err := st.Since(t.Context(), tenantA, []channel.Ref{refA}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Equalf(t, []string{"new-a", "newer-a"}, bodies(afterExpiry),
		"протухшее по собственному expiry сообщение не отдаётся и до прохода сборщика")

	removed, err = st.CollectGarbage(t.Context())
	require.NoError(t, err)
	assert.Equalf(t, 2, removed,
		"удаляются оба протухших тела: «old-a» и «old-b». Второе осталось сиротой ещё на первом проходе, "+
			"когда ушёл его индекс, но тело живёт ровно свой expiry — считать ссылки на тело хранилище не обязано")

	afterGC, err := st.Since(t.Context(), tenantA, []channel.Ref{refA}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Equalf(t, []string{"new-a", "newer-a"}, bodies(afterGC), "живые сообщения сборщик не трогает")

	tail, err := st.Since(t.Context(), tenantA, []channel.Ref{refA}, oldA)
	require.NoError(t, err)
	assert.Equalf(t, []string{"new-a", "newer-a"}, bodies(tail),
		"курсор, выданный до сборки мусора, продолжает работать: докачка идёт по mid, а не по позиции")
}
