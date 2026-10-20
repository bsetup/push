package hub

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Буфер писателя ограничен в байтах, а не только числом сообщений (П7-03,
// ADR-0043): шестьдесят четыре сообщения по мегабайту — это шестьдесят четыре
// мегабайта на соединение, и тысяча медленных клиентов съедала гигабайты.

// sized — сообщение, чья цена в буфере писателя ровно size байт; size не
// меньше цены пустого сообщения.
func sized(size int64) *pb.OutgoingMessage {
	body := size - protocol.NewOutgoing(&pb.OutgoingMessage{}).Size()
	return &pb.OutgoingMessage{Body: strings.Repeat("x", int(body))}
}

// Сообщения копятся, пока их цена в сумме не превысит предел; сообщение,
// которое его превысило бы, закрывает соединение переполнением.
func TestBufferIsBoundedByBytes(t *testing.T) {
	h := New(Options{BufferBytes: 2000})
	rcpt := []channel.Ref{privateRef(t, privA)}
	c := h.Add(tenantA, rcpt, noLimit)

	for i := range 4 {
		require.Equalf(t, 1, h.Broadcast(tenantA, rcpt, sized(500)), "сообщение %d помещается в 2000 байт буфера", i+1)
	}
	assert.Equalf(t, ReasonActive, c.Reason(), "ровно предел — ещё не переполнение")

	assert.Zerof(t, h.Broadcast(tenantA, rcpt, sized(300)), "сообщение сверх предела не доставляется")
	assert.Equalf(t, ReasonOverflow, c.Reason(), "сообщение сверх предела закрывает соединение переполнением")
}

// Пустой буфер принимает и сообщение крупнее предела: иначе такое сообщение
// не дошло бы ни до кого, сколько бы клиент ни читал.
func TestEmptyBufferAcceptsMessageLargerThanLimit(t *testing.T) {
	h := New(Options{BufferBytes: 100})
	rcpt := []channel.Ref{privateRef(t, privA)}
	c := h.Add(tenantA, rcpt, noLimit)

	assert.Equalf(t, 1, h.Broadcast(tenantA, rcpt, sized(1000)), "пустой буфер принимает крупное сообщение")
	assert.Equalf(t, ReasonActive, c.Reason(), "крупное сообщение в пустом буфере — не переполнение")
	assert.Zerof(t, h.Broadcast(tenantA, rcpt, sized(300)), "следом за ним не помещается ничего")
	assert.Equalf(t, ReasonOverflow, c.Reason(), "второе сообщение переполняет буфер")
}

// Отданное писателем освобождает буфер: предел — на неотданное, а не на всё,
// что прошло через соединение.
func TestReleasedBytesFreeTheBuffer(t *testing.T) {
	h := New(Options{BufferBytes: 1000})
	rcpt := []channel.Ref{privateRef(t, privA)}
	c := h.Add(tenantA, rcpt, noLimit)

	for i := range 10 {
		require.Equalf(t, 1, h.Broadcast(tenantA, rcpt, sized(600)), "сообщение %d обязано пройти: прошлое отдано", i+1)
		next(t, c)
	}
	assert.Equalf(t, ReasonActive, c.Reason(), "отданные сообщения не копятся в буфере")
}

// Переполнение отменяет контекст соединения: по нему писатель обрывает
// запись, начатую до переполнения, а не ждёт её срока с занятой памятью.
func TestOverflowCancelsConnectionContext(t *testing.T) {
	h := New(Options{BufferBytes: 300})
	rcpt := []channel.Ref{privateRef(t, privA)}
	c := h.Add(tenantA, rcpt, noLimit)
	require.NoErrorf(t, c.Context().Err(), "живое соединение — живой контекст")

	h.Broadcast(tenantA, rcpt, sized(300))
	h.Broadcast(tenantA, rcpt, sized(300))

	select {
	case <-c.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("переполнение обязано отменить контекст соединения")
	}
	assert.Equalf(t, ReasonOverflow, c.Reason(), "причина известна к отмене контекста")
}

// Соединение, переполнившееся, пока Add подключал его каналы по одному, не
// попадает в оставшиеся списки (П4-16): закрытое соединение иначе засчитывалось
// в max_conn_per_channel и вытесняло живое. Окно ставит точка остановки
// attachPause — между объявлением псевдонима второго канала и членством в нём.
func TestConnectionClosedWhileAttachingStaysOutOfRemainingChannels(t *testing.T) {
	const limit = 1
	h := New(Options{})
	second := pairRef(t, privB, pubB)
	live := h.Add(tenantA, []channel.Ref{second}, limit)

	calls := 0
	h.attachPause = func() {
		calls++
		if calls != 2 {
			return
		}
		// Первый канал подключён, второй — ещё нет: соединение уже в
		// реестре, и рассылка может его переполнить.
		h.shards[mustRef(t, privA)[0]].mu.RLock()
		list := h.shards[mustRef(t, privA)[0]].conns[key{tenant: tenantA, id: mustRef(t, privA)}]
		h.shards[mustRef(t, privA)[0]].mu.RUnlock()
		require.Lenf(t, list, 1, "на первом канале — новое соединение")
		h.drop(list[0], ReasonOverflow)
	}
	closed := h.Add(tenantA, []channel.Ref{pairRef(t, privA, pubA), second}, limit)
	h.attachPause = nil

	assert.Equalf(t, ReasonOverflow, closed.Reason(), "соединение закрыто переполнением посреди подключения")
	assert.Equalf(t, ReasonActive, live.Reason(),
		"закрытое соединение не засчитывается в max_conn_per_channel и не вытесняет живое")
	assert.Equalf(t, 1, h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubB)}, message("второй канал")),
		"на втором канале — только живое соединение, а псевдоним его публичной части цел")
	assert.Zerof(t, h.Broadcast(tenantA, []channel.Ref{publicRef(t, pubA)}, message("первый канал")),
		"объявления закрытого соединения сняты, псевдоним первого канала не остался висеть")
}

func mustRef(t *testing.T, hexID string) channel.ID {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoError(t, err)
	return id
}

// Запись о переполнении не называет прикладного кода: у переполнения его нет,
// и до шага 23 запись несла code=0, хотя клиенту уходит 1013 (П6-15). Код
// закрытия выбирает транспорт; у вытеснения прикладной код есть — 4029.
func TestOverflowRecordCarriesNoApplicationCode(t *testing.T) {
	var out strings.Builder
	h := New(Options{BufferBytes: 300, Logger: slog.New(slog.NewTextHandler(&out, nil))})
	rcpt := []channel.Ref{privateRef(t, privA)}
	h.Add(tenantA, rcpt, noLimit)

	h.Broadcast(tenantA, rcpt, sized(300))
	h.Broadcast(tenantA, rcpt, sized(300))

	require.Containsf(t, out.String(), "соединение закрыто реестром", "переполнение пишется в журнал: %s", out.String())
	assert.NotContainsf(t, out.String(), "code=", "у переполнения прикладного кода нет: %s", out.String())

	out.Reset()
	pair := []channel.Ref{pairRef(t, privB, pubB)}
	h.Add(tenantA, pair, 1)
	h.Add(tenantA, pair, 1)
	assert.Containsf(t, out.String(), "code=4029", "у вытеснения прикладной код есть: %s", out.String())
}

// Восстановление шины после разрыва снимает все соединения процесса — каждое
// один раз, на всех арендаторах и каналах, — причиной ReasonResync (П4-07,
// ADR-0044). Записи на каждое соединение нет: о снятии одной записью сообщает
// приём с шины.
func TestResyncDropsEveryConnectionOnce(t *testing.T) {
	var out strings.Builder
	h := New(Options{Logger: slog.New(slog.NewTextHandler(&out, nil))})
	conns := []*Conn{
		h.Add(tenantA, []channel.Ref{privateRef(t, privA), pairRef(t, privB, pubB)}, noLimit),
		h.Add(tenantA, []channel.Ref{privateRef(t, privA)}, noLimit),
		h.Add(tenantB, []channel.Ref{privateRef(t, privA)}, noLimit),
	}

	assert.Equalf(t, len(conns), h.Resync(), "снимаются все соединения, каждое один раз")
	for i, c := range conns {
		assert.Equalf(t, ReasonResync, c.Reason(), "соединение %d снято причиной восстановления шины", i)
	}
	assert.Zerof(t, h.Channels(), "реестр после снятия пуст")
	assert.NotContainsf(t, out.String(), "соединение закрыто реестром", "снятие после разрыва шины не пишется на каждое соединение")
	assert.Zerof(t, h.Resync(), "снимать больше нечего")
}
