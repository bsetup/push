package hub

import (
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
)

// Публичный идентификатор транслируется в приватный по карте псевдонимов
// реестра (docs/architecture.md §7.2). Здесь — её граничные случаи.

// Псевдоним живёт в пространстве арендатора, как и само соединение (FR-43):
// публичный идентификатор арендатора A в рассылке арендатора B не
// разрешается. Аудит П11 (мутант H04 «псевдоним без арендатора»): изоляция
// держалась только на ключе соединений и не была проверена для карты
// трансляции.
func TestPublicAliasIsTenantScoped(t *testing.T) {
	h := New(Options{})
	c := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA)}, noLimit)

	sent := h.Broadcast(tenantB, []channel.Ref{publicRef(t, pubA)}, message("чужой арендатор"))

	assert.Zerof(t, sent, "псевдоним арендатора A не должен разрешаться в рассылке арендатора B")
	assertNothing(t, c)
}

// Получатель, псевдонима которого в реестре нет, рассылку не обрывает:
// остальные получатели того же сообщения его получают. Аудит П11-05: мутант
// «break вместо continue» на неразрешённом псевдониме выживал.
func TestUnresolvedReceiverDoesNotStopBroadcast(t *testing.T) {
	h := New(Options{})
	c := h.Add(tenantA, []channel.Ref{privateRef(t, privA)}, noLimit)

	sent := h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubB), privateRef(t, privA)}, message("дальше по списку"))

	assert.Equalf(t, 1, sent, "неразрешённый псевдоним не должен обрывать рассылку остальным получателям")
	assert.Equalf(t, "дальше по списку", next(t, c).GetBody(), "получатель после неразрешённого обязан получить сообщение")
}

// Старое соединение пары (U, P) уходит, новое той же пары приходит
// одновременно — две вкладки одного пользователя, переподключение
// long-polling. Гонка поставлена точкой остановки, а не нагрузкой: снятие
// старого останавливается между шагом списка канала (канал уже пуст) и шагом
// карты псевдонимов, и в этот момент целиком проходит регистрация нового. На
// коде до шага 19 снятие, продолжив, удаляло псевдоним, который регистрация
// только что записала: новое соединение оставалось без псевдонима, и
// публикации на публичный U до него не доходили, пока кто-нибудь не
// переподпишется (П4-03).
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

// Зеркальное окно: регистрация нового соединения останавливается между двумя
// своими шагами, и в этот момент целиком проходит снятие старого. Псевдоним
// обязан пережить и такой порядок: объявил его не только уходящий.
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

// Вытесненное соединение снимается с учёта дважды: реестром при вытеснении и
// транспортом, когда тот закрывает сокет (Unsubscribe). Второе снятие не
// должно уносить псевдоним, который держит вытеснившее соединение: объявление
// снимается вместе с членством в канале, а не на каждый вызов снятия.
func TestAliasSurvivesRepeatedRemovalOfEvictedConnection(t *testing.T) {
	h := New(Options{})
	ref := pairRef(t, privA, pubA)
	old := h.Add(tenantA, []channel.Ref{ref}, 1)
	fresh := h.Add(tenantA, []channel.Ref{ref}, 1)
	require.Equalf(t, ReasonEvicted, old.Reason(), "лимит в одну связь обязан вытеснить старое соединение")

	h.Remove(old)
	h.Remove(old)

	assertAliasDelivers(t, h, fresh)

	// И обратная сторона: объявления вытесненного сняты при вытеснении, а не
	// забыты, — с уходом вытеснившего псевдоним не переживает объявивших его.
	plain := h.Add(tenantA, []channel.Ref{privateRef(t, privA)}, 1)
	h.Remove(fresh)
	assert.Zerof(t, h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("по забытому псевдониму")),
		"псевдоним, все объявления которого сняты, не должен находить получателя")
	assertNothing(t, plain)
}

// Соединение, уже видимое в списке канала, учтено в счётчике псевдонима:
// объявление идёт раньше членства. Третье соединение регистрируется, пока
// регистрация нового стоит между двумя своими шагами, и публикация в этот
// момент обязана найти его по псевдониму. При обратном порядке шагов новое
// соединение было бы уже в списке, но ещё не объявлено, третье вытеснило бы
// его лимитом в одну связь и сняло бы с псевдонима чужое объявление.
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
	// Не next: третье соединение к этому моменту и вытеснено, и с сообщением в
	// буфере, а next выбирает между Out и Done случайно. Рассылка синхронна —
	// сообщение уже в буфере или его нет вовсе.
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

// Псевдоним, объявленный для двух разных приватных каналов, ведёт в тот, что
// объявлен позже, — как pubChannels.set оригинала (adapter.js:55-58), — и
// уход прежнего владельца его не уносит: запись карты принадлежит уже другому
// каналу.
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

// Соединение на приватном канале одно, сколько бы элементов списка его ни
// называли: два элемента с одним приватным каналом и разными публичными — это
// одна связь канала и два псевдонима, как во множестве соединений оригинала
// (adapter.js:31-58). Ядро убирает только совпадающие элементы (ADR-0037), а
// такие совпадающими не являются; реестр обязан не вытеснять соединение им
// самим и не доставлять ему копию на каждый элемент.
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

// Тот же сценарий, что у теста с точками остановки, — нагрузкой: старое и
// новое соединение пары в своих горутинах, без управления порядком. Под -race
// на коде до шага 19 гонку ловили 3–4 итерации из ста тысяч; это не
// доказательство исправления, а проверка, что точки остановки не пропустили
// другого окна. Соединения одного реестра сменяют друг друга по цепочке, как
// переподключения одной вкладки.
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

// assertAliasDelivers проверяет, что публикация на публичный pubA доходит до
// соединения c, и только до него.
func assertAliasDelivers(t *testing.T, h *Hub, c *Conn) {
	t.Helper()
	require.NotNilf(t, c, "новое соединение обязано быть зарегистрировано")
	sent := h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("через псевдоним"))
	require.Equalf(t, 1, sent, "живое соединение пары обязано получать публикации на публичный идентификатор")
	assert.Equalf(t, "через псевдоним", next(t, c).GetBody(), "сообщение по псевдониму обязано дойти до живого соединения")
}
