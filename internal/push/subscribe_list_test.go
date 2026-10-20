package push

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
)

// Список каналов подписки: повторы и предел длины (ADR-0037). Вынесено из
// subscribe_test.go по сущности — это правила самого списка, а не жизненного
// цикла подписки.

// Повтор канала в CHANNEL_ID — одна подписка, а не две: на коде до шага 19
// соединение регистрируется по каналу дважды, получает каждое сообщение
// дважды и при max_conn_per_channel = 1 вытесняет само себя (П4-08).
func TestRepeatedChannelInSubscriptionDoesNotEvictItself(t *testing.T) {
	tight := testLimits()
	tight.MaxConnPerChannel = 1
	tn := tenantWithLimits(t, tight)
	core := newCore(t, Options{})
	pair := channel.Ref{Private: mustID(t, chanPrivate), Public: mustID(t, chanPublic), HasPublic: true}

	sub, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: tn, Refs: []channel.Ref{pair, pair}})
	require.NoErrorf(t, err, "подписка с повтором канала обязана проходить")
	assert.Equalf(t, hub.ReasonActive, sub.Conn.Reason(), "повтор канала не должен вытеснять соединение им самим")

	_, err = core.Publish(t.Context(), PublishRequest{Tenant: tn, Trust: Trusted,
		Batch: batch(incoming(message("одно", 60, privateReceiver(t, chanPrivate))))})
	require.NoErrorf(t, err, "публикация обязана приниматься")

	assert.Equalf(t, "одно", receive(t, sub.Conn).GetBody(), "подписчик обязан получить сообщение")
	select {
	case got := <-sub.Conn.Out():
		extra := got.Message
		t.Fatalf("сообщение доставлено повторно: %q", extra.GetBody())
	case <-time.After(50 * time.Millisecond):
	}
}

// Повторы убираются до всех потребителей списка, а не только до реестра:
// докачка по повторённому каналу отдала бы каждое сообщение дважды — по разу
// на каждую копию ключа индекса, — а отметка присутствия на PostgreSQL
// отказала бы целиком: INSERT … ON CONFLICT DO UPDATE не трогает одну строку
// дважды за запрос (П4-08). Порядок — по первому появлению канала.
func TestRepeatedChannelIsReadAndMarkedOnce(t *testing.T) {
	store := newFakeStore()
	presence := newFakePresence()
	core := newCore(t, Options{Store: store, Presence: presence})
	first, second := ref(t, chanPrivate), ref(t, chanOther)

	sub, err := core.Subscribe(t.Context(), SubscribeRequest{
		Tenant: testTenant(t), Refs: []channel.Ref{first, second, first, second, first}, Cursor: cursor(t),
	})
	require.NoErrorf(t, err, "подписка с повторами обязана проходить")

	unique := []channel.Ref{first, second}
	assert.Equalf(t, unique, store.sinceRefs(), "история читается по каждому каналу один раз, в порядке первого появления")
	touched := presence.touches()
	require.Lenf(t, touched, 1, "подписка обязана отметить присутствие ровно один раз")
	assert.Equalf(t, unique, touched[0], "метка ставится по каждому каналу один раз")
	assert.Equalf(t, unique, sub.Conn.Refs(),
		"соединение помнит каналы без повторов: по ним же продлевается присутствие на каждом pong")
}

// Число каналов в CHANNEL_ID подписки ограничено: на коде до шага 19 предела
// нет, и одна подписка на десятки тысяч каналов — это память реестра и
// O(N) работы под блокировкой шарда при каждом снятии (П3-06; 14 000 повторов
// — 15,5 мс на одно снятие и 872 КиБ на соединение). Отказ — 4018, как у
// любого другого списка каналов длиннее max_channels_per_request, и он
// случается до всякой работы: ни истории, ни реестра, ни присутствия.
func TestSubscribeRejectsChannelListBeyondLimit(t *testing.T) {
	refs := make([]channel.Ref, 14000)
	for i := range refs {
		refs[i] = channel.Ref{Private: mustID(t, channelHex(i))}
	}
	store := newFakeStore()
	presence := newFakePresence()
	core := newCore(t, Options{Store: store, Presence: presence})

	sub, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: refs, Cursor: cursor(t)})
	if err == nil {
		core.Unsubscribe(sub.Conn)
	}

	require.Errorf(t, err, "подписка на %d каналов обязана отвергаться кодом отказа", len(refs))
	assert.Equalf(t, protocol.CodeTooManyChannels, codeOf(t, err), "список каналов подписки сверх предела обязан давать 4018")
	assert.Nilf(t, store.sinceRefs(), "история по отвергнутому списку не читается")
	assert.Emptyf(t, presence.touches(), "присутствие по отвергнутому списку не отмечается")
	assert.Zerof(t, core.Hub().Channels(), "отвергнутая подписка не оставляет ни одной записи в реестре")
}

// Граница включительная, как у остальных списков каналов: ровно
// max_channels_per_request каналов — подписка, на один больше — 4018.
func TestSubscriptionLimitIsInclusive(t *testing.T) {
	core := newCore(t, Options{})
	limit := testLimits().MaxChannelsPerRequest

	sub, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: distinctRefs(t, limit)})
	require.NoErrorf(t, err, "подписка ровно на %d каналов обязана проходить", limit)
	core.Unsubscribe(sub.Conn)

	_, err = core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: distinctRefs(t, limit+1)})
	assert.Equalf(t, protocol.CodeTooManyChannels, codeOf(t, err), "подписка на %d каналов обязана давать 4018", limit+1)
}

// Предел считается по списку, как его прислал клиент, — до удаления повторов:
// 4018 говорит о длине запроса, а не о том, сколько в нём оказалось разных
// каналов. Иначе предел не ограничивал бы ни разбор, ни проверку подписей
// элементов, которые транспорт успел сделать до ядра.
func TestSubscriptionLimitCountsRepeats(t *testing.T) {
	core := newCore(t, Options{})
	limit := testLimits().MaxChannelsPerRequest
	refs := make([]channel.Ref, limit+1)
	for i := range refs {
		refs[i] = ref(t, chanPrivate)
	}

	_, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: refs})

	assert.Equalf(t, protocol.CodeTooManyChannels, codeOf(t, err),
		"%d копий одного канала — это список длиннее предела, и он обязан давать 4018", limit+1)
}

// Предел поарендный (FR-44): ядро берёт max_channels_per_request арендатора, а
// не общий.
func TestSubscriptionLimitIsPerTenant(t *testing.T) {
	own := testLimits()
	own.MaxChannelsPerRequest = 3
	tn := tenantWithLimits(t, own)
	core := newCore(t, Options{})

	sub, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: tn, Refs: distinctRefs(t, 3)})
	require.NoErrorf(t, err, "подписка в пределе арендатора обязана проходить")
	core.Unsubscribe(sub.Conn)

	_, err = core.Subscribe(t.Context(), SubscribeRequest{Tenant: tn, Refs: distinctRefs(t, 4)})
	assert.Equalf(t, protocol.CodeTooManyChannels, codeOf(t, err),
		"четыре канала при пределе арендатора в три обязаны давать 4018, хотя общий предел — сто")
}

// Канал без публичной части лимиту соединений не подлежит (FR-35), поэтому
// вытеснить сам себя он не может, — но двойная доставка у него та же: по
// копии на каждый повтор (П4-08).
func TestSubscriptionOfRepeatsOnlyDeliversOnce(t *testing.T) {
	core := newCore(t, Options{})
	tn := testTenant(t)
	sub, err := core.Subscribe(t.Context(), SubscribeRequest{
		Tenant: tn, Refs: []channel.Ref{ref(t, chanPrivate), ref(t, chanPrivate), ref(t, chanPrivate)},
	})
	require.NoErrorf(t, err, "подписка из повторов одного канала обязана проходить")

	_, err = core.Publish(t.Context(), request(t, Trusted,
		batch(incoming(message("одно", 60, privateReceiver(t, chanPrivate))))))
	require.NoErrorf(t, err, "публикация обязана приниматься")

	assert.Equalf(t, "одно", receive(t, sub.Conn).GetBody(), "подписчик обязан получить сообщение")
	select {
	case got := <-sub.Conn.Out():
		extra := got.Message
		t.Fatalf("сообщение доставлено по копии на каждый повтор: %q", extra.GetBody())
	case <-time.After(50 * time.Millisecond):
	}
}

// distinctRefs — n разных приватных каналов.
func distinctRefs(t *testing.T, n int) []channel.Ref {
	t.Helper()
	refs := make([]channel.Ref, n)
	for i := range refs {
		refs[i] = channel.Ref{Private: mustID(t, channelHex(i))}
	}
	return refs
}
