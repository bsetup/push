package storetest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

// FR-28: сообщение с expiry = 0 получает mid и уходит живым подписчикам, но в
// хранилище не попадает — ни телом, ни ссылкой в индексе.
func testCommitEphemeral(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())
	ref := privateRef(t, chanA)

	ephemeral := put(t, st, tenantA, "эфемерное", 0, ref)
	require.Falsef(t, ephemeral.IsZero(), "эфемерное сообщение обязано получить mid: клиенту нужен курсор")

	got, err := st.Since(t.Context(), tenantA, []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Emptyf(t, got, "эфемерное сообщение не докачивается по курсору (FR-28)")

	last, err := st.LastID(t.Context(), tenantA, []channel.Ref{ref})
	require.NoError(t, err)
	assert.Truef(t, last.IsZero(), "эфемерное сообщение не сдвигает последний mid канала: получено %s", last)
}

// FR-29: expiry ограничивается сверху storage.message_ttl. Ограниченное
// значение и хранится, и возвращается — выдача обязана совпадать с тем, что
// хранилище на самом деле удержит.
func testCommitClampsExpiry(t *testing.T, newStore Factory) {
	clk := newClock()
	opts := clk.options()
	opts.MessageTTL = shortTTL
	st := newStore(t, opts)
	ref := privateRef(t, chanA)

	put(t, st, tenantA, "сутки", dayExpiry, ref)
	put(t, st, tenantA, "минута", 60, ref)

	got, err := st.Since(t.Context(), tenantA, []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	require.Equalf(t, 2, len(got), "оба сообщения обязаны сохраниться")
	assert.Equalf(t, uint32(shortTTL.Seconds()), got[0].GetExpiry(),
		"expiry сверх message_ttl обязан быть срезан до потолка (FR-29)")
	assert.Equalf(t, uint32(60), got[1].GetExpiry(), "expiry в пределах потолка обязан остаться как есть")

	clk.Advance(61 * time.Second)
	got, err = st.Since(t.Context(), tenantA, []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Equalf(t, []string{"сутки"}, bodies(got),
		"минутное сообщение обязано пропасть из выдачи по собственному expiry, не дожидаясь сборщика мусора")

	clk.Advance(shortTTL)
	got, err = st.Since(t.Context(), tenantA, []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Emptyf(t, got, "за потолком message_ttl не остаётся ничего: срезанный expiry обязан быть настоящим")
}

// Публикация без получателей — тихий выход оригинала: ни тела, ни ссылок, но
// и не ошибка (docs/compatibility.md §1.4).
func testCommitWithoutReceivers(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())
	ref := privateRef(t, chanA)

	put(t, st, tenantA, "в никуда", dayExpiry)
	kept := put(t, st, tenantA, "по адресу", dayExpiry, ref)

	got, err := st.Since(t.Context(), tenantA, []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	assert.Equalf(t, []string{"по адресу"}, bodies(got), "сообщение без получателей не попадает ни в один индекс")

	last, err := st.LastID(t.Context(), tenantA, []channel.Ref{ref})
	require.NoError(t, err)
	assert.Equalf(t, kept.String(), last.String(), "последний mid канала считается по его собственному индексу")
}
