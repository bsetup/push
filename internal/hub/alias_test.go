package hub

import (
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
)

func TestPublicAliasIsTenantScoped(t *testing.T) {
	h := New(Options{})
	c := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA)}, noLimit)

	sent := h.Broadcast(tenantB, []channel.Ref{publicRef(t, pubA)}, message("чужой арендатор"))

	assert.Zerof(t, sent, "рассылка арендатора B по идентификатору арендатора A не должна дойти до его соединения")
	assertNothing(t, c)
}

func TestSamePublicIDOfTwoTenantsLeadsToOwnChannels(t *testing.T) {
	h := New(Options{})
	a := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA)}, noLimit)
	b := h.Add(tenantB, []channel.Ref{pairRef(t, privB, pubA)}, noLimit)

	sent := h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("арендатору A"))
	require.Equalf(t, 1, sent, "рассылка арендатора A по общему публичному идентификатору обязана найти одно соединение")
	assert.Equalf(t, "арендатору A", next(t, a).GetBody(), "сообщение обязано дойти до соединения арендатора A")
	assertNothing(t, b)

	sent = h.Broadcast(tenantB, []channel.Ref{publicRef(t, pubA)}, message("арендатору B"))
	require.Equalf(t, 1, sent, "рассылка арендатора B по общему публичному идентификатору обязана найти одно соединение")
	assert.Equalf(t, "арендатору B", next(t, b).GetBody(), "сообщение обязано дойти до соединения арендатора B")
	assertNothing(t, a)
}

func TestAliasDeclarationsAreCountedPerTenant(t *testing.T) {
	h := New(Options{})
	ref := pairRef(t, privA, pubA)
	a := h.Add(tenantA, []channel.Ref{ref}, noLimit)
	b := h.Add(tenantB, []channel.Ref{ref}, noLimit)

	h.Remove(a)
	h.Remove(b)

	plain := h.Add(tenantA, []channel.Ref{privateRef(t, privA)}, noLimit)
	assert.Zerof(t, h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("по снятому псевдониму")),
		"псевдоним арендатора A, все объявления которого сняты, не должен находить получателя")
	assertNothing(t, plain)
}

func TestUnresolvedReceiverDoesNotStopBroadcast(t *testing.T) {
	h := New(Options{})
	c := h.Add(tenantA, []channel.Ref{privateRef(t, privA)}, noLimit)

	sent := h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubB), privateRef(t, privA)}, message("дальше по списку"))

	assert.Equalf(t, 1, sent, "неразрешённый псевдоним не должен обрывать рассылку остальным получателям")
	assert.Equalf(t, "дальше по списку", next(t, c).GetBody(), "получатель после неразрешённого обязан получить сообщение")
}

// detachPause останавливает снятие между списком канала и картой псевдонимов.
func TestAliasSurvivesNewPairRegisteredWhileOldLeaves(t *testing.T) {
	h := New(Options{})
	ref := pairRef(t, privA, pubA)
	old := h.Add(tenantA, []channel.Ref{ref}, noLimit)

	var fresh *Conn
	paused := 0
	h.detachPause = func() {
		paused++
		fresh = h.Add(tenantA, []channel.Ref{ref}, noLimit)
	}
	h.Remove(old)
	h.detachPause = nil
	require.Equalf(t, 1, paused, "точка остановки снятия обязана сработать ровно раз")

	assertAliasDelivers(t, h, fresh)
}

// attachPause останавливает регистрацию, пока старое соединение снимается.
func TestAliasSurvivesOldPairLeavingWhileNewRegisters(t *testing.T) {
	h := New(Options{})
	ref := pairRef(t, privA, pubA)
	old := h.Add(tenantA, []channel.Ref{ref}, noLimit)

	paused := 0
	h.attachPause = func() {
		paused++
		h.Remove(old)
	}
	fresh := h.Add(tenantA, []channel.Ref{ref}, noLimit)
	h.attachPause = nil
	require.Equalf(t, 1, paused, "точка остановки регистрации обязана сработать ровно раз")

	assertAliasDelivers(t, h, fresh)
}

func TestAliasSurvivesRepeatedRemovalOfEvictedConnection(t *testing.T) {
	h := New(Options{})
	ref := pairRef(t, privA, pubA)
	old := h.Add(tenantA, []channel.Ref{ref}, 1)
	fresh := h.Add(tenantA, []channel.Ref{ref}, 1)
	require.Equalf(t, ReasonEvicted, old.Reason(), "лимит в одну связь обязан вытеснить старое соединение")

	h.Remove(old)
	h.Remove(old)

	assertAliasDelivers(t, h, fresh)

	plain := h.Add(tenantA, []channel.Ref{privateRef(t, privA)}, 1)
	h.Remove(fresh)
	assert.Zerof(t, h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("по забытому псевдониму")),
		"псевдоним, все объявления которого сняты, не должен находить получателя")
	assertNothing(t, plain)
}

func TestAliasIsDeclaredBeforeConnectionJoinsChannel(t *testing.T) {
	h := New(Options{})
	ref := pairRef(t, privA, pubA)

	var third *Conn
	during := -1
	h.attachPause = func() {
		h.attachPause = nil
		third = h.Add(tenantA, []channel.Ref{ref}, 1)
		during = h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("в окне регистрации"))
	}
	fresh := h.Add(tenantA, []channel.Ref{ref}, 1)
	require.NotNilf(t, third, "точка остановки регистрации обязана сработать")

	assert.Equalf(
		t,
		1,
		during,
		"публикация в окне регистрации обязана найти по псевдониму соединение, уже стоящее в списке канала",
	)
	require.Equalf(t, 1, third.Queued(), "сообщение обязано лежать в буфере соединения, зарегистрированного в окне")
	assert.Equalf(
		t,
		"в окне регистрации",
		third.Take().Message.GetBody(),
		"до соединения, зарегистрированного в окне, обязано дойти именно это сообщение",
	)
	assert.Equalf(
		t,
		ReasonEvicted,
		third.Reason(),
		"лимит в одну связь обязан вытеснить более старое соединение, когда новое встанет в список",
	)
	assertAliasDelivers(t, h, fresh)
}

func TestAliasReassignedToAnotherChannelSurvivesPreviousOwner(t *testing.T) {
	h := New(Options{})
	first := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA)}, noLimit)
	second := h.Add(tenantA, []channel.Ref{pairRef(t, privB, pubA)}, noLimit)

	h.Remove(first)

	sent := h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("последнему объявившему"))
	assert.Equalf(t, 1, sent, "псевдоним обязан пережить уход прежнего владельца")
	assert.Equalf(t, "последнему объявившему", next(t, second).GetBody(),
		"псевдоним ведёт в приватный канал, объявленный последним")
}

func TestConnectionIsOnPrivateChannelOnce(t *testing.T) {
	h := New(Options{})
	c := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA), pairRef(t, privA, pubB)}, 1)
	require.Equalf(t, ReasonActive, c.Reason(), "соединение не должно вытеснять само себя вторым элементом того же канала")

	for _, rcpt := range []channel.Ref{privateRef(t, privA), publicRef(t, pubA), publicRef(t, pubB)} {
		sent := h.Broadcast(tenantA, []channel.Ref{rcpt}, message("одно"))
		assert.Equalf(t, 1, sent, "рассылка по %v обязана насчитать одну доставку, а не по копии на элемент", rcpt)
		assert.Equalf(t, "одно", next(t, c).GetBody(), "соединение обязано получить сообщение по %v", rcpt)
		assertNothing(t, c)
	}

	h.Remove(c)
	assert.Zerof(t, h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubB)}, message("после снятия")),
		"снятие обязано унести оба объявленных псевдонима")
	assert.Zerof(t, h.Channels(), "снятие обязано опустошить реестр")
}

func TestAliasSurvivesConcurrentReconnectOfPair(t *testing.T) {
	ref := pairRef(t, privA, pubA)
	const iterations = 20_000
	h := New(Options{})
	old := h.Add(tenantA, []channel.Ref{ref}, noLimit)
	lost := 0
	for range iterations {
		var wg sync.WaitGroup
		var fresh *Conn
		wg.Add(2)
		go func() { defer wg.Done(); h.Remove(old) }()
		go func() {
			defer wg.Done()
			runtime.Gosched()
			fresh = h.Add(tenantA, []channel.Ref{ref}, noLimit)
		}()
		wg.Wait()
		if h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("через псевдоним")) == 0 {
			lost++
		}
		old = fresh
	}
	h.Remove(old)

	assert.Zerof(
		t,
		lost,
		"живое соединение пары обязано получать публикации на публичный идентификатор; псевдоним потерян в %d из %d итераций",
		lost,
		iterations,
	)
	assert.Zerof(t, h.Channels(), "после снятия последнего соединения реестр обязан быть пуст")
}

func assertAliasDelivers(t *testing.T, h *Hub, c *Conn) {
	t.Helper()
	require.NotNilf(t, c, "новое соединение обязано быть зарегистрировано")
	sent := h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("через псевдоним"))
	require.Equalf(t, 1, sent, "живое соединение пары обязано получать публикации на публичный идентификатор")
	assert.Equalf(t, "через псевдоним", next(t, c).GetBody(), "сообщение по псевдониму обязано дойти до живого соединения")
}
