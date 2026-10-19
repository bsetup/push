package push

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/tenant"
)

// Подписка с курсором отдаёт накопленное после него: клиент, переподключившись,
// получает пропущенное и продолжает с того же места (FR-14).
func TestSubscribeReturnsBacklogAfterCursor(t *testing.T) {
	store := newFakeStore()
	store.since = []*pb.OutgoingMessage{{Body: "пропущенное"}}
	core := newCore(t, Options{Store: store})
	refs := []channel.Ref{ref(t, chanPrivate)}

	sub, err := core.Subscribe(t.Context(), SubscribeRequest{
		Tenant: testTenant(t), Refs: refs, Cursor: cursor(t),
	})
	require.NoErrorf(t, err, "подписка с курсором обязана пройти")

	require.Lenf(t, sub.Backlog, 1, "накопленное после курсора обязано вернуться подписчику")
	assert.Equalf(t, "пропущенное", sub.Backlog[0].GetBody(), "докачка обязана отдать сообщение хранилища")
	assert.Equalf(t, refs, store.sinceRefs(), "история читается по каналам подписки")
}

// Без курсора история не читается вовсе: клиент подписывается «с нуля», и
// лишний запрос к хранилищу на каждом подключении был бы платой ни за что.
func TestSubscribeWithoutCursorDoesNotReadHistory(t *testing.T) {
	store := newFakeStore()
	store.since = []*pb.OutgoingMessage{{Body: "не должно прийти"}}
	core := newCore(t, Options{Store: store})

	sub, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: []channel.Ref{ref(t, chanPrivate)}})
	require.NoErrorf(t, err, "подписка без курсора обязана пройти")

	assert.Emptyf(t, sub.Backlog, "без курсора накопленное не отдаётся")
	assert.Nilf(t, store.sinceRefs(), "без курсора хранилище не опрашивается вовсе")
}

// Пустая выборка по курсору — не повод закрывать подписку: соединение остаётся
// живым и получает следующее сообщение (FR-14, docs/architecture.md §7.2).
func TestSubscribeWithEmptyBacklogStaysLive(t *testing.T) {
	core := newCore(t, Options{})
	tn := testTenant(t)

	sub, err := core.Subscribe(t.Context(), SubscribeRequest{
		Tenant: tn, Refs: []channel.Ref{ref(t, chanPrivate)}, Cursor: cursor(t),
	})
	require.NoErrorf(t, err, "подписка обязана пройти")
	require.Emptyf(t, sub.Backlog, "после курсора ничего не накопилось")

	_, err = core.Publish(t.Context(), request(t, Trusted,
		batch(incoming(message("новое", 60, privateReceiver(t, chanPrivate))))))
	require.NoErrorf(t, err, "публикация обязана пройти")

	assert.Equalf(t, "новое", receive(t, sub.Conn).GetBody(), "живая подписка обязана получить следующее сообщение")
}

// Отказ чтения истории виден клиенту кодом 4011 — в отличие от отказа записи
// при публикации, о котором издатель не узнаёт (ADR-0004).
func TestSubscribeFailsWhenHistoryUnreadable(t *testing.T) {
	store := newFakeStore()
	store.sinceErr = errors.New("хранилище недоступно")
	core := newCore(t, Options{Store: store})

	_, err := core.Subscribe(t.Context(), SubscribeRequest{
		Tenant: testTenant(t), Refs: []channel.Ref{ref(t, chanPrivate)}, Cursor: cursor(t),
	})

	assert.Equalf(t, protocol.CodeCouldNotGetLastMessages, codeOf(t, err), "нечитаемая история обязана давать 4011")
}

// Подписка без единого канала невозможна: 4010, тот же код, что и у ошибки
// разбора CHANNEL_ID.
func TestSubscribeRejectsEmptyChannelList(t *testing.T) {
	core := newCore(t, Options{})

	_, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t)})

	assert.Equalf(t, protocol.CodeWrongChannelID, codeOf(t, err), "подписка без каналов обязана давать 4010")
}

// Метка присутствия ставится по всем каналам соединения, а не по первому
// (ADR-0009, FR-39).
func TestSubscribeTouchesEveryChannel(t *testing.T) {
	presence := newFakePresence()
	core := newCore(t, Options{Presence: presence})
	refs := []channel.Ref{ref(t, chanPrivate), ref(t, chanOther)}

	_, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: refs})
	require.NoErrorf(t, err, "подписка обязана пройти")

	touched := presence.touches()
	require.Lenf(t, touched, 1, "подписка обязана отметить присутствие ровно один раз")
	assert.Equalf(t, refs, touched[0], "отмечаются все каналы подписки, а не первый")
}

// Каждый pong обновляет метку присутствия соединения (FR-39): соединение
// живёт дольше срока метки, и без продления оно исчезало бы из channelStats.
func TestTouchRefreshesPresenceOfConnection(t *testing.T) {
	presence := newFakePresence()
	core := newCore(t, Options{Presence: presence})
	refs := []channel.Ref{ref(t, chanPrivate), ref(t, chanOther)}
	sub, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: refs})
	require.NoErrorf(t, err, "подписка обязана пройти")

	require.NoErrorf(t, core.Touch(t.Context(), sub.Conn), "продление метки обязано проходить")

	touched := presence.touches()
	require.Lenf(t, touched, 2, "продление обязано быть отдельной отметкой")
	assert.Equalf(t, refs, touched[1], "продлеваются все каналы соединения")
}

// Лимит связей канала — поарендный (FR-35, FR-44): ядро передаёт реестру
// значение арендатора, а не общее.
func TestSubscribeAppliesTenantConnectionLimit(t *testing.T) {
	tight := testLimits()
	tight.MaxConnPerChannel = 1
	tn := tenantWithLimits(t, tight)
	core := newCore(t, Options{})
	subscription := []channel.Ref{{Private: mustID(t, chanPrivate), Public: mustID(t, chanPublic), HasPublic: true}}

	first, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: tn, Refs: subscription})
	require.NoErrorf(t, err, "первая подписка обязана пройти")
	second, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: tn, Refs: subscription})
	require.NoErrorf(t, err, "вторая подписка обязана приниматься всегда")

	assert.Equalf(t, hub.ReasonEvicted, first.Conn.Reason(), "самая старая связь канала обязана уступить место новой")
	assert.Equalf(t, hub.ReasonActive, second.Conn.Reason(), "новое соединение принимается даже сверх лимита")
}

// Повтор канала в CHANNEL_ID — одна подписка, а не две: на коде до шага 19
// соединение регистрируется по каналу дважды, получает каждое сообщение
// дважды и при max_conn_per_channel = 1 вытесняет само себя (П4-08).
func TestRepeatedChannelInSubscriptionDoesNotEvictItself(t *testing.T) {
	t.Skip("шаг 19: П4-08")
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
	case extra := <-sub.Conn.Out():
		t.Fatalf("сообщение доставлено повторно: %q", extra.GetBody())
	case <-time.After(50 * time.Millisecond):
	}
}

// Число каналов в CHANNEL_ID подписки ограничено: на коде до шага 19 предела
// нет, и одна подписка на десятки тысяч каналов — это память реестра и
// O(N) работы под блокировкой шарда при каждом снятии (П3-06; 14 000 повторов
// — 15,5 мс на одно снятие и 872 КиБ на соединение).
func TestSubscribeRejectsChannelListBeyondLimit(t *testing.T) {
	t.Skip("шаг 19: П3-06")
	refs := make([]channel.Ref, 14000)
	for i := range refs {
		refs[i] = channel.Ref{Private: mustID(t, channelHex(i))}
	}
	core := newCore(t, Options{})

	sub, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: refs})
	if err == nil {
		core.Unsubscribe(sub.Conn)
	}

	require.Errorf(t, err, "подписка на %d каналов обязана отвергаться кодом отказа", len(refs))
}

// Снятая подписка перестаёт получать публикации.
func TestUnsubscribeStopsDelivery(t *testing.T) {
	core := newCore(t, Options{})
	sub, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: []channel.Ref{ref(t, chanPrivate)}})
	require.NoErrorf(t, err, "подписка обязана пройти")

	core.Unsubscribe(sub.Conn)

	_, err = core.Publish(t.Context(), request(t, Trusted,
		batch(incoming(message("после отписки", 60, privateReceiver(t, chanPrivate))))))
	require.NoErrorf(t, err, "публикация обязана пройти")

	select {
	case msg := <-sub.Conn.Out():
		t.Fatalf("снятая подписка получила сообщение %q", msg.GetBody())
	case <-time.After(50 * time.Millisecond):
	}
}

// Конверт с шины доходит до локальных подписчиков: так публикация на одном
// инстансе доезжает до подписчика на другом (FR-37).
func TestConsumeDeliversForeignEnvelopes(t *testing.T) {
	bus := newFakeBus()
	core := newCore(t, Options{Bus: bus})
	sub, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: []channel.Ref{ref(t, chanPrivate)}})
	require.NoErrorf(t, err, "подписка обязана пройти")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = core.Consume(ctx) }()

	bus.stream <- Envelope{
		Origin:  "host-2-11111-0badc0de",
		Tenant:  testTenant(t).ID,
		Rcpt:    []channel.Ref{ref(t, chanPrivate)},
		Message: &pb.OutgoingMessage{Body: "с чужого инстанса"},
	}

	assert.Equalf(t, "с чужого инстанса", receive(t, sub.Conn).GetBody(), "конверт чужого инстанса обязан дойти до подписчика")
}

// Собственный конверт отбрасывается: локальным соединениям сообщение уже
// доставлено при публикации, и второй раз оно ушло бы тем же сокетам (FR-38).
func TestConsumeSkipsOwnEnvelopes(t *testing.T) {
	bus := newFakeBus()
	core := newCore(t, Options{Bus: bus})
	sub, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: []channel.Ref{ref(t, chanPrivate)}})
	require.NoErrorf(t, err, "подписка обязана пройти")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = core.Consume(ctx) }()

	bus.stream <- Envelope{
		Origin:  testOrigin,
		Tenant:  testTenant(t).ID,
		Rcpt:    []channel.Ref{ref(t, chanPrivate)},
		Message: &pb.OutgoingMessage{Body: "эхо собственной публикации"},
	}
	bus.stream <- Envelope{
		Origin:  "host-2-11111-0badc0de",
		Tenant:  testTenant(t).ID,
		Rcpt:    []channel.Ref{ref(t, chanPrivate)},
		Message: &pb.OutgoingMessage{Body: "с чужого инстанса"},
	}

	// Второй конверт — маркер: если первый дошёл, он придёт раньше.
	assert.Equalf(t, "с чужого инстанса", receive(t, sub.Conn).GetBody(),
		"собственная публикация не должна возвращаться с шины")
}

// Last-Message-Id на таймауте long-poll без курсора — реальный последний
// идентификатор каналов подписки (FR-13). Транспорт ссылки на Store не имеет и
// иметь не должен (NFR-12), поэтому спрашивает значение у ядра.
func TestLastIDReturnsStoreValue(t *testing.T) {
	store := newFakeStore()
	store.last = cursor(t)
	core := newCore(t, Options{Store: store})

	id, err := core.LastID(t.Context(), testTenant(t), []channel.Ref{ref(t, chanPrivate)})

	require.NoErrorf(t, err, "чтение последнего идентификатора обязано проходить")
	assert.Equalf(t, cursor(t).String(), id.String(), "ядро обязано отдать значение хранилища как есть")
}

// Пустая история — нулевой идентификатор, а не ошибка: заголовок в этом случае
// уходит пустой строкой (FR-13).
func TestLastIDOnEmptyHistoryIsZero(t *testing.T) {
	core := newCore(t, Options{})

	id, err := core.LastID(t.Context(), testTenant(t), []channel.Ref{ref(t, chanPrivate)})

	require.NoErrorf(t, err, "пустая история — не отказ хранилища")
	assert.Truef(t, id.IsZero(), "у канала без истории последнего идентификатора нет, получено %s", id)
}

// Отказ хранилища на чтении последнего идентификатора виден клиенту тем же
// кодом 4011, что и отказ докачки (docs/compatibility.md §5.2).
func TestLastIDFailsWithLastMessagesCode(t *testing.T) {
	store := newFakeStore()
	store.lastErr = errors.New("хранилище недоступно")
	core := newCore(t, Options{Store: store})

	_, err := core.LastID(t.Context(), testTenant(t), []channel.Ref{ref(t, chanPrivate)})

	assert.Equalf(t, protocol.CodeCouldNotGetLastMessages, codeOf(t, err),
		"нечитаемый последний идентификатор обязан давать 4011")
}

// --- вспомогательное ---

// cursor — непустой курсор докачки.
func cursor(t *testing.T) protocol.MessageID {
	t.Helper()
	id, err := protocol.NewMessageID(base, 1)
	require.NoErrorf(t, err, "курсор обязан собираться")
	return id
}

func mustID(t *testing.T, hexID string) channel.ID {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return id
}

// tenantWithLimits — арендатор с собственными лимитами, как его отдаёт реестр.
func tenantWithLimits(t *testing.T, limits config.Limits) *tenant.Tenant {
	t.Helper()
	reg := tenant.NewRegistry(
		tenant.Default{Key: testKey, Algo: "sha1", Limits: testLimits()},
		tenant.NewConfigSource([]config.Tenant{{ID: "portal-a", Key: testKey, Enabled: true, Limits: limits}}),
	)
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр арендаторов обязан загружаться")
	tn, err := reg.Resolve(t.Context(), "", "")
	require.NoErrorf(t, err, "единственный арендатор обязан резолвиться")
	return tn
}
