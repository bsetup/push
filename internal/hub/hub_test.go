package hub

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
)

const (
	// Идентификаторы каналов. Настоящие порождаются как md5; реестру важна
	// только различимость, поэтому они читаемые.
	privA   = "aa000000000000000000000000000001"
	privB   = "bb000000000000000000000000000002"
	pubA    = "cc000000000000000000000000000003"
	pubB    = "dd000000000000000000000000000004"
	tenantA = "portal-a"
	tenantB = "portal-b"

	// noLimit — «лимит соединений на канал не проверяется»: тесты, которым он
	// не нужен, не должны случайно упереться в него.
	noLimit = 0
)

// Сообщение, адресованное приватному каналу подписки, доходит до соединения.
func TestBroadcastReachesSubscriberOfPrivateChannel(t *testing.T) {
	h := New(Options{})
	c := h.Add(tenantA, []channel.Ref{privateRef(t, privA)}, noLimit)

	sent := h.Broadcast(tenantA, []channel.Ref{privateRef(t, privA)}, message("привет"))

	assert.Equalf(t, 1, sent, "рассылка обязана насчитать ровно одну доставку")
	assert.Equalf(t, "привет", next(t, c).GetBody(), "подписчик приватного канала обязан получить сообщение")
}

// Публичный канал — псевдоним приватного: карта трансляции живёт в реестре
// (docs/architecture.md §7.2), поэтому публикация на публичный идентификатор
// находит соединение, объявившее его при подписке.
func TestBroadcastToPublicIDTranslatesToPrivateChannel(t *testing.T) {
	h := New(Options{})
	c := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA)}, noLimit)

	sent := h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("через псевдоним"))

	assert.Equalf(t, 1, sent, "публикация на публичный идентификатор обязана дойти по карте трансляции")
	assert.Equalf(t, "через псевдоним", next(t, c).GetBody(), "соединение обязано получить сообщение публичного канала")
}

// Чужой канал, чужой арендатор и незаявленный публичный идентификатор — три
// разных способа не получить сообщение (FR-43).
func TestBroadcastDoesNotLeakBeyondAddressee(t *testing.T) {
	tests := []struct {
		name   string
		tenant string
		rcpt   func(t *testing.T) channel.Ref
	}{
		{name: "другой канал", tenant: tenantA, rcpt: func(t *testing.T) channel.Ref { return privateRef(t, privB) }},
		{name: "другой арендатор", tenant: tenantB, rcpt: func(t *testing.T) channel.Ref { return privateRef(t, privA) }},
		{
			name:   "необъявленный публичный идентификатор",
			tenant: tenantA,
			rcpt:   func(t *testing.T) channel.Ref { return publicRef(t, pubB) },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := New(Options{})
			c := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA)}, noLimit)

			sent := h.Broadcast(tt.tenant, []channel.Ref{tt.rcpt(t)}, message("не для этого соединения"))

			assert.Zerof(t, sent, "рассылка не должна находить получателя")
			assertNothing(t, c)
		})
	}
}

// Порядок доставки одному подписчику сохраняется (NFR-25): в однопоточном
// оригинале он получался бесплатно, у нас его держит единственный буфер
// соединения.
func TestBroadcastKeepsDeliveryOrder(t *testing.T) {
	h := New(Options{})
	c := h.Add(tenantA, []channel.Ref{privateRef(t, privA)}, noLimit)

	const count = 50
	for i := range count {
		h.Broadcast(tenantA, []channel.Ref{privateRef(t, privA)}, message(body(i)))
	}

	for i := range count {
		assert.Equalf(t, body(i), next(t, c).GetBody(), "сообщение №%d пришло не на своём месте", i)
	}
}

// Снятое с учёта соединение перестаёт быть получателем и по приватному
// каналу, и по псевдониму.
func TestRemoveStopsDelivery(t *testing.T) {
	h := New(Options{})
	c := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA)}, noLimit)

	h.Remove(c)

	assert.Zerof(t, h.Broadcast(tenantA, []channel.Ref{privateRef(t, privA)}, message("после снятия")),
		"снятое с учёта соединение не получает публикаций на приватный канал")
	assert.Zerof(t, h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("после снятия")),
		"снятое с учёта соединение не получает публикаций на свой псевдоним")
	assert.Equalf(t, ReasonRemoved, c.Reason(), "снятие с учёта — штатная причина выбытия")
}

// Запись карты трансляции не переживает последнего подписчика канала. Иначе
// публикация на псевдоним доходила бы до соединения, которое этот псевдоним не
// заявляло, — а карта росла бы неограниченно.
func TestTranslationDoesNotOutliveItsSubscriber(t *testing.T) {
	h := New(Options{})
	declared := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA)}, noLimit)
	h.Remove(declared)

	// Тот же приватный канал, но псевдоним не заявлен.
	plain := h.Add(tenantA, []channel.Ref{privateRef(t, privA)}, noLimit)

	sent := h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("по забытому псевдониму"))

	assert.Zerof(t, sent, "псевдоним, снятый вместе с объявившим его соединением, не должен находить получателя")
	assertNothing(t, plain)
}

// Число каналов с локальными подписчиками — то, что уходит в запись процесса
// полем channels, и одновременно единственный внешний способ увидеть, что
// реестр не копит осиротевшие записи снятых соединений.
func TestChannelsCountsOnlyLiveSubscriptions(t *testing.T) {
	h := New(Options{})
	require.Zerof(t, h.Channels(), "пустой реестр не знает ни одного канала")

	withAlias := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA)}, noLimit)
	sameChannel := h.Add(tenantA, []channel.Ref{privateRef(t, privA)}, noLimit)
	otherChannel := h.Add(tenantA, []channel.Ref{privateRef(t, privB)}, noLimit)
	otherTenant := h.Add(tenantB, []channel.Ref{privateRef(t, privA)}, noLimit)

	assert.Equalf(t, 3, h.Channels(),
		"считаются каналы, а не соединения: два канала арендатора %q и один канал арендатора %q", tenantA, tenantB)

	for _, c := range []*Conn{withAlias, sameChannel, otherChannel, otherTenant} {
		h.Remove(c)
	}
	assert.Zerof(t, h.Channels(), "снятие всех соединений обязано опустошить реестр, а не оставить пустые записи")
}

// privateRef — подписка или получатель без публичной части.
func privateRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Private: id}
}

// publicRef — получатель, адресованный публичным идентификатором: приватной
// части у такого адреса нет (Receiver.isPrivate = false оригинала).
func publicRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Public: id, HasPublic: true}
}

// pairRef — подписка на канал с публичным псевдонимом.
func pairRef(t *testing.T, privateHex, publicHex string) channel.Ref {
	t.Helper()
	ref := privateRef(t, privateHex)
	pub := publicRef(t, publicHex)
	ref.Public, ref.HasPublic = pub.Public, true
	return ref
}

func message(body string) *pb.OutgoingMessage { return &pb.OutgoingMessage{Body: body} }

func body(i int) string { return fmt.Sprintf("сообщение %d", i) }

// next достаёт очередное сообщение соединения. Ожидание с таймаутом, а не
// time.Sleep: доставка асинхронна по природе, но обязана быть быстрой.
func next(t *testing.T, c *Conn) *pb.OutgoingMessage {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		if o := c.Take(); o != nil {
			c.Release(o)
			return o.Message
		}
		select {
		case <-c.Ready():
		case <-c.Done():
			t.Fatalf("соединение закрыто (%v) вместо доставки сообщения", c.Reason())
			return nil
		case <-deadline:
			t.Fatalf("сообщение не пришло за две секунды")
			return nil
		}
	}
}

// assertNothing проверяет, что соединению ничего не адресовано. Короткое окно
// вместо мгновенной проверки: рассылка идёт вне блокировки реестра, и
// мгновенная проверка пропустила бы доставку, случившуюся на такт позже.
func assertNothing(t *testing.T, c *Conn) {
	t.Helper()
	assert.Neverf(t, func() bool { return c.Queued() > 0 }, 50*time.Millisecond, time.Millisecond,
		"соединение получило чужое сообщение")
}

// Рассылка всем соединениям арендатора нужна остановке (ADR-0007) и считает
// именно соединения: подписчик трёх каналов обязан получить команду один раз, а
// не по копии на канал. Обычной рассылке дедупликация не нужна и там её нет
// намеренно (docs/compatibility.md §1.5), здесь — обязательна.
func TestBroadcastTenantReachesEveryConnectionOnce(t *testing.T) {
	h := New(Options{})
	many := h.Add(tenantA, []channel.Ref{privateRef(t, privA), pairRef(t, privB, pubB)}, noLimit)
	single := h.Add(tenantA, []channel.Ref{privateRef(t, privB)}, noLimit)

	sent := h.BroadcastTenant(tenantA, message("остановка"))

	assert.Equalf(t, 2, sent, "рассылка обязана насчитать по одной доставке на соединение")
	assert.Equalf(t, "остановка", next(t, many).GetBody(),
		"подписчик нескольких каналов обязан получить команду")
	assert.Zerof(t, many.Queued(), "второй копии команды у соединения быть не должно")
	assert.Equalf(t, "остановка", next(t, single).GetBody(),
		"соединение, делящее канал с другим, обязано получить свою копию")
}

// Сообщение одного арендатора не уходит соединениям другого, даже на том же
// идентификаторе канала: mid у арендаторов независимы (ADR-0002), и чужой
// курсор сбил бы докачку (FR-43). Каналы обоих арендаторов лежат в одном шарде
// (общий старший байт), и чужой ключ в шарде не останавливает обход своих:
// при восьми своих и восьми чужих ключах порядок обхода карты не спрячет
// обрыв на первом чужом.
func TestBroadcastTenantSkipsOtherTenants(t *testing.T) {
	h := New(Options{})
	var own, foreign []*Conn
	for i := range 8 {
		hexID := fmt.Sprintf("ee%030x", i+1)
		own = append(own, h.Add(tenantB, []channel.Ref{privateRef(t, hexID)}, noLimit))
		foreign = append(foreign, h.Add(tenantA, []channel.Ref{privateRef(t, hexID)}, noLimit))
	}

	sent := h.BroadcastTenant(tenantB, message("остановка"))

	assert.Equalf(t, len(own), sent, "доставка обязана насчитаться по каждому своему соединению")
	for i, c := range own {
		assert.Equalf(t, 1, c.Queued(), "своё соединение %d обязано получить команду", i)
	}
	for i, c := range foreign {
		assert.Zerof(t, c.Queued(), "соединение %d чужого арендатора команды не получает", i)
	}
}

// Арендаторы реестра — те, у кого есть хоть одно соединение, без повторов:
// остановка собирает по ним предупреждения, и лишний арендатор стоил бы mid,
// а пропущенный — предупреждения.
func TestTenantsListsTenantsWithConnections(t *testing.T) {
	h := New(Options{})
	h.Add(tenantB, []channel.Ref{privateRef(t, privA), privateRef(t, privB)}, noLimit)
	gone := h.Add(tenantA, []channel.Ref{privateRef(t, privA)}, noLimit)
	h.Add(tenantB, []channel.Ref{privateRef(t, privA)}, noLimit)

	assert.Equalf(t, []string{tenantA, tenantB}, h.Tenants(), "оба арендатора с соединениями, по разу")

	h.Remove(gone)
	assert.Equalf(t, []string{tenantB}, h.Tenants(), "арендатор без соединений из списка выбывает")
}

// Каналы соединения отдаются копией (SAF-05): срез уходит в порты —
// Presence.Touch на каждом pong и Store.LastID на таймауте long-polling, — и
// драйвер, переставивший или переписавший полученный срез, не должен менять
// каналы, по которым соединение продлевает присутствие дальше.
func TestRefsHandsOutCopyOfSubscription(t *testing.T) {
	h := New(Options{})
	c := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA), privateRef(t, privB)}, noLimit)
	want := []channel.Ref{pairRef(t, privA, pubA), privateRef(t, privB)}

	got := c.Refs()
	got[0] = privateRef(t, privB)
	slices.Reverse(got)

	assert.Equalf(t, want, c.Refs(), "правка среза, отданного наружу, не должна менять каналы соединения")
}
