package hub

import (
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"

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

// Старое соединение пары (P, U) уходит, новое той же пары приходит
// одновременно — две вкладки одного пользователя, переподключение
// long-polling. На коде до шага 19 снятие видит «канал пуст» до регистрации
// нового соединения, а удаляет псевдоним после того, как регистрация его
// записала: новое соединение остаётся без псевдонима, и публикации на
// публичный U до него не доходят, пока кто-нибудь не переподпишется (П4-03).
//
// Тест вероятностный — под -race гонку ловят 3–4 итерации из ста тысяч, без
// детектора гонок она почти не видна, — и это свидетельство дефекта, а не
// проверка исправления: шаг 19 заменяет его детерминированным тестом с
// точками остановки.
func TestAliasSurvivesConcurrentReconnectOfPair(t *testing.T) {
	t.Skip("шаг 19: П4-03")
	ref := pairRef(t, privA, pubA)
	const iterations = 100_000
	lost := 0
	for range iterations {
		h := New(Options{})
		old := h.Add(tenantA, []channel.Ref{ref}, noLimit)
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
		h.Remove(fresh)
	}

	assert.Zerof(t, lost, "живое соединение пары обязано получать публикации на публичный идентификатор; псевдоним потерян в %d из %d итераций",
		lost, iterations)
}
