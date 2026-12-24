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
	privA   = "aa000000000000000000000000000001"
	privB   = "bb000000000000000000000000000002"
	pubA    = "cc000000000000000000000000000003"
	pubB    = "dd000000000000000000000000000004"
	tenantA = "portal-a"
	tenantB = "portal-b"

	noLimit = 0
)

func TestBroadcastReachesSubscriberOfPrivateChannel(t *testing.T) {
	h := New(Options{})
	c := h.Add(tenantA, []channel.Ref{privateRef(t, privA)}, noLimit)

	sent := h.Broadcast(tenantA, []channel.Ref{privateRef(t, privA)}, message("привет"))

	assert.Equalf(t, 1, sent, "рассылка обязана насчитать ровно одну доставку")
	assert.Equalf(t, "привет", next(t, c).GetBody(), "подписчик приватного канала обязан получить сообщение")
}

func TestBroadcastToPublicIDTranslatesToPrivateChannel(t *testing.T) {
	h := New(Options{})
	c := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA)}, noLimit)

	sent := h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("через псевдоним"))

	assert.Equalf(t, 1, sent, "публикация на публичный идентификатор обязана дойти по карте трансляции")
	assert.Equalf(t, "через псевдоним", next(t, c).GetBody(), "соединение обязано получить сообщение публичного канала")
}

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

func TestTranslationDoesNotOutliveItsSubscriber(t *testing.T) {
	h := New(Options{})
	declared := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA)}, noLimit)
	h.Remove(declared)

	plain := h.Add(tenantA, []channel.Ref{privateRef(t, privA)}, noLimit)

	sent := h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("по забытому псевдониму"))

	assert.Zerof(t, sent, "псевдоним, снятый вместе с объявившим его соединением, не должен находить получателя")
	assertNothing(t, plain)
}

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

func privateRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Private: id}
}

func publicRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Public: id, HasPublic: true}
}

func pairRef(t *testing.T, privateHex, publicHex string) channel.Ref {
	t.Helper()
	ref := privateRef(t, privateHex)
	pub := publicRef(t, publicHex)
	ref.Public, ref.HasPublic = pub.Public, true
	return ref
}

func message(body string) *pb.OutgoingMessage { return &pb.OutgoingMessage{Body: body} }

func body(i int) string { return fmt.Sprintf("сообщение %d", i) }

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

// Окно ожидания учитывает доставку вне блокировки реестра.
func assertNothing(t *testing.T, c *Conn) {
	t.Helper()
	assert.Neverf(t, func() bool { return c.Queued() > 0 }, 50*time.Millisecond, time.Millisecond,
		"соединение получило чужое сообщение")
}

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

// Ключи обоих арендаторов в одном шарде проверяют продолжение обхода.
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

func TestTenantsListsTenantsWithConnections(t *testing.T) {
	h := New(Options{})
	h.Add(tenantB, []channel.Ref{privateRef(t, privA), privateRef(t, privB)}, noLimit)
	gone := h.Add(tenantA, []channel.Ref{privateRef(t, privA)}, noLimit)
	h.Add(tenantB, []channel.Ref{privateRef(t, privA)}, noLimit)

	assert.Equalf(t, []string{tenantA, tenantB}, h.Tenants(), "оба арендатора с соединениями, по разу")

	h.Remove(gone)
	assert.Equalf(t, []string{tenantB}, h.Tenants(), "арендатор без соединений из списка выбывает")
}

func TestRefsHandsOutCopyOfSubscription(t *testing.T) {
	h := New(Options{})
	c := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA), privateRef(t, privB)}, noLimit)
	want := []channel.Ref{pairRef(t, privA, pubA), privateRef(t, privB)}

	got := c.Refs()
	got[0] = privateRef(t, privB)
	slices.Reverse(got)

	assert.Equalf(t, want, c.Refs(), "правка среза, отданного наружу, не должна менять каналы соединения")
}
