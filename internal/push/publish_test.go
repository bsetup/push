package push

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Публикация доходит до локальных подписчиков через реестр соединений и несёт
// идентификатор, выданный хранилищем: клиент получит его как курсор докачки.
func TestPublishDeliversToLocalSubscribers(t *testing.T) {
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Hub: h})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	_, err := core.Publish(t.Context(), request(t, Trusted,
		batch(incoming(message("здравствуйте", 60, privateReceiver(t, chanPrivate))))))
	require.NoErrorf(t, err, "публикация обязана пройти")

	got := receive(t, conn)
	assert.Equalf(t, "здравствуйте", got.GetBody(), "подписчик обязан получить тело сообщения")
	id, err := protocol.MessageIDFromBytes(got.GetId())
	require.NoErrorf(t, err, "сообщение обязано нести выданный хранилищем mid")
	assert.Equalf(t, base.Unix(), int64(got.GetCreated()),
		"created обязан совпадать со временем создания, зашитым в mid (%s)", id)
}

// Конверт на шину несёт uid издателя, арендатора и получателей: приёмник
// резолвит их по своей карте трансляции и отбрасывает собственные публикации
// (FR-37, FR-38).
func TestPublishSendsEnvelopeToBus(t *testing.T) {
	bus := newFakeBus()
	core := newCore(t, Options{Bus: bus})

	_, err := core.Publish(t.Context(), request(t, Trusted,
		batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate))))))
	require.NoErrorf(t, err, "публикация обязана пройти")
	// Конверт уходит своей горутиной отправителя (ADR-0039); Drain дожидается
	// его, как и остановка процесса.
	require.NoErrorf(t, core.Drain(t.Context()), "очередь шины обязана опустеть")

	sent := bus.envelopes()
	require.Lenf(t, sent, 1, "на шину обязан уйти ровно один конверт")
	assert.Equalf(t, testOrigin, sent[0].Origin, "конверт обязан нести uid процесса-издателя")
	assert.Equalf(t, testTenant(t).ID, sent[0].Tenant, "конверт обязан нести арендатора публикации")
	assert.Equalf(t, []channel.Ref{ref(t, chanPrivate)}, sent[0].Rcpt, "конверт обязан нести получателей как есть")
}

// Сообщение расходится подписчикам только после того, как легло в историю
// (I1, ADR-0039): клиент, переподключившийся с курсором между рассылкой и
// записью, иначе не получил бы его ни живьём, ни докачкой (П4-01). Ответ
// издателю это не задерживает — его транспорт отдаёт до исполнения
// (ADR-0004), а возврат Publish означает «исполнено».
func TestPublishBroadcastsOnlyAfterStoreAppendCompletes(t *testing.T) {
	store := newFakeStore()
	store.gate = make(chan struct{})
	release := sync.OnceFunc(func() { close(store.gate) })
	t.Cleanup(release)
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Hub: h})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	req := request(t, Trusted, batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate)))))
	done := make(chan error, 1)
	go func() {
		_, err := core.Publish(context.Background(), req)
		done <- err
	}()

	<-store.entered
	assert.Emptyf(t, conn.Out(), "пока запись не завершилась, рассылать нечего")
	select {
	case err := <-done:
		t.Fatalf("публикация вернулась раньше записи: %v", err)
	default:
	}

	release()
	require.NoErrorf(t, <-done, "отпущенная публикация обязана завершиться успехом")
	assert.Lenf(t, store.appends(), 1, "сообщение обязано лечь в историю")
	assert.Equalf(t, "тело", receive(t, conn).GetBody(), "после записи сообщение уходит подписчику")
}

// Отказ записи не долетает до вызывающего кода никаким кодом ответа — это лог
// и метрика на стороне сервера (ADR-0004, docs/architecture.md §9).
func TestPublishHidesStoreFailureFromCaller(t *testing.T) {
	store := newFakeStore()
	store.appendErr = errors.New("хранилище недоступно")
	core := newCore(t, Options{Store: store})

	_, err := core.Publish(t.Context(), request(t, Trusted,
		batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate))))))

	require.NoErrorf(t, err, "неудачная запись не меняет ответ издателю")
	assert.Lenf(t, store.appends(), 1, "запись обязана быть предпринята до возврата")
}

// expiry ограничивается сверху message_ttl (FR-29) — и в том, что уходит
// живым подписчикам, и в том, что ложится в хранилище: выдача обязана
// совпадать с тем, что хранилище на самом деле удержит.
func TestPublishClampsExpiryToMessageTTL(t *testing.T) {
	store := newFakeStore()
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Hub: h})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	const week = 7 * 24 * 60 * 60
	_, err := core.Publish(t.Context(), request(t, Trusted,
		batch(incoming(message("тело", week, privateReceiver(t, chanPrivate))))))
	require.NoErrorf(t, err, "публикация обязана пройти")

	const day = uint32(24 * 60 * 60)
	assert.Equalf(t, day, receive(t, conn).GetExpiry(), "живому подписчику уходит уже ограниченный expiry")
	assert.Equalf(t, day, store.appends()[0].msg.GetExpiry(), "в хранилище ложится тот же ограниченный expiry")
}

// Эфемерное сообщение доставляется живым подписчикам и получает mid, но в
// хранилище не попадает (FR-28).
func TestPublishSkipsStorageForEphemeralMessage(t *testing.T) {
	store := newFakeStore()
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Hub: h})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	_, err := core.Publish(t.Context(), request(t, Trusted, batch(incoming(
		message("эфемерное", 0, privateReceiver(t, chanPrivate)),
		message("обычное", 60, privateReceiver(t, chanPrivate)),
	))))
	require.NoErrorf(t, err, "публикация обязана пройти")
	// Возврат Publish означает «группа исполнена»: проверка «эфемерное не
	// записано» не может пройти оттого, что его запись просто не успела.

	assert.Equalf(t, "эфемерное", receive(t, conn).GetBody(), "эфемерное сообщение доставляется живым подписчикам")
	assert.Equalf(t, "обычное", receive(t, conn).GetBody(), "порядок доставки сохраняется")

	written := store.appends()
	require.Lenf(t, written, 1, "в хранилище обязано лечь только неэфемерное сообщение")
	assert.Equalf(t, "обычное", written[0].msg.GetBody(), "сообщение с expiry = 0 в хранилище не попадает")
}

// Отказ выдачи идентификатора — отказ публикации: mid входит во внешний
// контракт как курсор докачки, и сообщение без него клиенту бесполезно.
func TestPublishFailsWhenIDCannotBeIssued(t *testing.T) {
	store := newFakeStore()
	store.nextErr = errors.New("счётчик арендатора исчерпан")
	core := newCore(t, Options{Store: store})

	_, err := core.Publish(t.Context(), request(t, Trusted,
		batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate))))))

	require.Errorf(t, err, "без выданного mid публикация обязана отказать")
}

// channelStats отвечает по каждому каналу в порядке запроса и повторяет его
// признак приватности (docs/compatibility.md §7.2).
func TestChannelStatsAnswersFromPresence(t *testing.T) {
	presence := newFakePresence()
	presence.markOnline(t, chanPrivate)
	core := newCore(t, Options{Presence: presence})

	resp, err := core.Publish(t.Context(), request(t, Trusted, batch(channelStats(
		privateChannelID(t, chanOther),
		privateChannelID(t, chanPrivate),
	))))
	require.NoErrorf(t, err, "запрос статистики каналов обязан пройти")

	got := resp.GetResponses()
	require.Lenf(t, got, 1, "на один запрос статистики обязан прийти один ответ")
	stats := got[0].GetChannelStats().GetChannels()
	require.Lenf(t, stats, 2, "ответ обязан содержать оба запрошенных канала")
	assert.Equalf(t, idBytes(t, chanOther), stats[0].GetId(), "порядок ответа обязан совпадать с порядком запроса")
	assert.Falsef(t, stats[0].GetIsOnline(), "канал без метки присутствия обязан быть офлайн")
	assert.Truef(t, stats[1].GetIsOnline(), "канал с меткой присутствия обязан быть онлайн")
	assert.Truef(t, stats[1].GetIsPrivate(), "признак приватности обязан повторять запрос")
}

// Недоступный Presence не роняет запрос: channelStats отвечает «никто не
// онлайн» (docs/architecture.md §9).
func TestChannelStatsAnswersOfflineWhenPresenceFails(t *testing.T) {
	presence := newFakePresence()
	presence.err = errors.New("реестр присутствия недоступен")
	core := newCore(t, Options{Presence: presence})

	resp, err := core.Publish(t.Context(), request(t, Trusted, batch(channelStats(privateChannelID(t, chanPrivate)))))

	require.NoErrorf(t, err, "отказ Presence не должен отменять ответ клиенту")
	stats := resp.GetResponses()[0].GetChannelStats().GetChannels()
	require.Lenf(t, stats, 1, "ответ обязан прийти по каждому запрошенному каналу")
	assert.Falsef(t, stats[0].GetIsOnline(), "при недоступном Presence канал отвечает «не в сети»")
}

// shortPresence — драйвер присутствия, ответивший короче запроса: так ведёт
// себя сломанный или чужой драйвер, а не исправный.
type shortPresence struct{ *fakePresence }

func (shortPresence) Online(context.Context, string, []channel.Ref) ([]bool, error) {
	return []bool{}, nil
}

// Ответ Presence короче списка каналов не роняет запрос, а читается как
// «никто не онлайн» — так же, как отказ драйвера. Аудит П11-06: защита от
// короткого ответа не была покрыта, и мутант без неё доходил до паники.
func TestShortPresenceAnswerReadsAsOffline(t *testing.T) {
	core := newCore(t, Options{Presence: shortPresence{newFakePresence()}})

	var resp *pb.ResponseBatch
	var err error
	require.NotPanicsf(t, func() {
		resp, err = core.Publish(t.Context(), request(t, Trusted, batch(channelStats(privateChannelID(t, chanPrivate)))))
	}, "короткий ответ Presence не должен ронять запрос")

	require.NoErrorf(t, err, "короткий ответ Presence не должен отменять ответ клиенту")
	stats := resp.GetResponses()[0].GetChannelStats().GetChannels()
	require.Lenf(t, stats, 1, "ответ обязан прийти по каждому запрошенному каналу")
	assert.Falsef(t, stats[0].GetIsOnline(), "при коротком ответе Presence канал отвечает «не в сети»")
}

// serverStats доверенному источнику отдаёт тот же JSON, что и GET
// /server-stat/, обёрнутый в JsonResponse (docs/compatibility.md §9.2).
func TestServerStatsReturnsJSONFromSource(t *testing.T) {
	const want = `[{"pid":84213}]`
	core := newCore(t, Options{ServerStats: func(context.Context) (string, error) { return want, nil }})

	resp, err := core.Publish(t.Context(), request(t, Trusted, batch(serverStats())))
	require.NoErrorf(t, err, "запрос статистики процессов обязан пройти")

	require.Lenf(t, resp.GetResponses(), 1, "на запрос статистики обязан прийти один ответ")
	assert.Equalf(t, want, resp.GetResponses()[0].GetServerStats().GetJson(), "ответ обязан нести JSON источника")
}

// receive достаёт очередное сообщение соединения.
func receive(t *testing.T, conn *hub.Conn) *pb.OutgoingMessage {
	t.Helper()
	select {
	case msg := <-conn.Out():
		return msg
	case <-time.After(2 * time.Second):
		t.Fatalf("сообщение не дошло до подписчика за две секунды")
		return nil
	}
}
