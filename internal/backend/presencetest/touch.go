package presencetest

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
)

func testTouchEveryChannel(t *testing.T, newPresence Factory) {
	p := newPresence(t, newClock().options())
	subscription := []channel.Ref{
		privateRef(t, chanA),
		privateRef(t, chanB),
		publicRef(t, chanPub),
	}

	touch(t, p, tenantA, subscription...)

	got := online(t, p, tenantA, subscription...)
	assert.Equalf(t, []bool{true, true, true}, got,
		"каждый канал подписки обязан быть онлайн, а не только первый в списке (ADR-0009)")
}

func testTouchBothParts(t *testing.T, newPresence Factory) {
	p := newPresence(t, newClock().options())

	touch(t, p, tenantA, pairRef(t, chanA, chanPub))

	got := online(t, p, tenantA, privateRef(t, chanA), publicRef(t, chanPub))
	assert.Equalf(t, []bool{true, true}, got,
		"отметка канала с псевдонимом обязана помечать обе его части")
}

func testTouchOverlappingElements(t *testing.T, newPresence Factory) {
	const chanPub2 = "dd000000000000000000000000000004"
	for _, tt := range []struct {
		name string
		subs []channel.Ref
	}{
		{"общая приватная часть", []channel.Ref{pairRef(t, chanA, chanPub), pairRef(t, chanA, chanPub2)}},
		{"пара и её приватная часть", []channel.Ref{pairRef(t, chanA, chanPub), privateRef(t, chanA)}},
		{"общая публичная часть", []channel.Ref{pairRef(t, chanA, chanPub), pairRef(t, chanB, chanPub)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPresence(t, newClock().options())

			touch(t, p, tenantA, tt.subs...)

			assert.Equalf(t, slices.Repeat([]bool{true}, len(tt.subs)), online(t, p, tenantA, tt.subs...),
				"каждый элемент подписки с общей частью обязан быть онлайн")
		})
	}
}

func testMarkLifetime(t *testing.T, newPresence Factory) {
	c := newClock()
	p := newPresence(t, c.options())
	ref := privateRef(t, chanA)

	touch(t, p, tenantA, ref)

	c.Advance(onlineTTL)
	assert.Equalf(t, []bool{true}, online(t, p, tenantA, ref),
		"через online_ttl (%s) метка ещё жива: срок — online_ttl + online_delta", onlineTTL)

	c.Advance(onlineDelta + time.Second)
	assert.Equalf(t, []bool{false}, online(t, p, tenantA, ref),
		"через online_ttl + online_delta (%s) метка обязана протухнуть", onlineTTL+onlineDelta)
}

func testTouchRenews(t *testing.T, newPresence Factory) {
	c := newClock()
	p := newPresence(t, c.options())
	ref := privateRef(t, chanA)

	touch(t, p, tenantA, ref)
	c.Advance(onlineTTL)
	touch(t, p, tenantA, ref)
	c.Advance(onlineTTL)

	assert.Equalf(t, []bool{true}, online(t, p, tenantA, ref),
		"через %s после первой отметки метка жива только продлением", 2*onlineTTL)
}

func testOnlineKeepsOrder(t *testing.T, newPresence Factory) {
	p := newPresence(t, newClock().options())

	touch(t, p, tenantA, privateRef(t, chanA))

	got := online(t, p, tenantA, privateRef(t, chanB), privateRef(t, chanA), publicRef(t, chanPub))
	assert.Equalf(t, []bool{false, true, false}, got,
		"порядок ответа обязан совпадать с порядком запроса, а офлайн-канал — отвечать false")
}

func testTenantIsolation(t *testing.T, newPresence Factory) {
	p := newPresence(t, newClock().options())
	refA, refB := privateRef(t, chanA), privateRef(t, chanB)

	touch(t, p, tenantA, refA)
	touch(t, p, tenantB, refB)

	assert.Equalf(t, []bool{true, false}, online(t, p, tenantA, refA, refB),
		"арендатор %q обязан видеть свою метку и не видеть метку арендатора %q", tenantA, tenantB)
	assert.Equalf(t, []bool{false, true}, online(t, p, tenantB, refA, refB),
		"арендатор %q обязан видеть свою метку и не видеть метку арендатора %q", tenantB, tenantA)
}

func testOnlineWithoutChannels(t *testing.T, newPresence Factory) {
	p := newPresence(t, newClock().options())

	got, err := p.Online(t.Context(), tenantA, nil)

	require.NoErrorf(t, err, "пустой список каналов — не отказ драйвера")
	assert.Emptyf(t, got, "на пустой запрос отвечают пустым списком, а не догадкой")
}

func testListAtCeiling(t *testing.T, newPresence Factory) {
	p := newPresence(t, newClock().options())
	refs := make([]channel.Ref, config.MaxChannelsPerListCeiling)
	for i := range refs {
		refs[i] = pairRef(t, fmt.Sprintf("%032x", 2*i+1), fmt.Sprintf("%032x", 2*i+2))
	}

	touch(t, p, tenantA, refs...)

	got := online(t, p, tenantA, refs...)
	assert.Equalf(t, -1, slices.Index(got, false),
		"все %d каналов списка наибольшей длины обязаны быть онлайн", len(refs))
}
