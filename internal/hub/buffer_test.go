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

// Буфер писателя ограничен только байтами, числа мест у очереди нет
// (ADR-0043 и поправка к нему).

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

// Отданное писателем освобождает буфер: предел действует на неотданное.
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
// запись, начатую до переполнения (ADR-0043).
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
// попадает в оставшиеся списки (см. attach): закрытое соединение
// засчиталось бы в max_conn_per_channel и вытеснило живое. Окно ставит точка
// остановки attachPause между объявлением псевдонима второго канала и
// членством в нём.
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
// а код закрытия выбирает транспорт (drop). Запись о вытеснении называет
// code=4029.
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

// Resync снимает все соединения процесса, каждое один раз, на всех
// арендаторах и каналах, причиной ReasonResync (ADR-0044). Записи на
// соединение нет (drop): о снятии одной записью сообщает приём с шины.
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
	assert.NotContainsf(
		t,
		out.String(),
		"соединение закрыто реестром",
		"снятие после разрыва шины не пишется на каждое соединение",
	)
	assert.Zerof(t, h.Resync(), "снимать больше нечего")
}

// ResyncTenant снимает соединения одного арендатора, каждое один раз, причиной
// ReasonResync, — и только их: издатель потерял конверты этого арендатора, а
// соединения остальных получили всё (ADR-0080). Каналы у арендаторов те же:
// изоляция держится на ключе реестра, а не на идентификаторе канала (FR-43).
func TestResyncTenantKeepsOtherTenants(t *testing.T) {
	var out strings.Builder
	h := New(Options{Logger: slog.New(slog.NewTextHandler(&out, nil))})
	rcpt := []channel.Ref{privateRef(t, privA), pairRef(t, privB, pubB)}
	dropped := []*Conn{h.Add(tenantA, rcpt, noLimit), h.Add(tenantA, rcpt[:1], noLimit)}
	kept := h.Add(tenantB, rcpt, noLimit)

	assert.Equalf(t, len(dropped), h.ResyncTenant(tenantA), "снимаются соединения арендатора, каждое один раз")
	for i, c := range dropped {
		assert.Equalf(t, ReasonResync, c.Reason(), "соединение %d арендатора %q снято причиной восстановления шины",
			i, tenantA)
	}
	assert.Equalf(t, ReasonActive, kept.Reason(), "соединение арендатора %q на тех же каналах остаётся", tenantB)
	assert.Equalf(t, 1, h.Broadcast(tenantB, rcpt[:1], message(`"после"`)),
		"соседний арендатор получает рассылку и после снятия чужих соединений")
	assert.NotContainsf(t, out.String(), "соединение закрыто реестром",
		"снятие арендатора не пишется на каждое соединение: о нём одной записью сообщает приём с шины")
	assert.Zerof(t, h.ResyncTenant(tenantA), "снимать у арендатора больше нечего")
}

// Тысяча мелких сообщений (push.partMessages, партия конвейера, ADR-0040),
// ещё никем не вычитанных, не закрывает соединение: очередь ограничена только
// байтами (поправка ADR-0043), и всё доходит целиком и по порядку.
func TestPartitionSizedBurstFitsWhileBytesFit(t *testing.T) {
	h := New(Options{})
	rcpt := []channel.Ref{privateRef(t, privA)}
	c := h.Add(tenantA, rcpt, noLimit)

	const partition = 1000
	for i := range partition {
		require.Equalf(t, 1, h.Broadcast(tenantA, rcpt, message(body(i))),
			"сообщение %d партии из %d мелких помещается в буфер в мегабайт", i+1, partition)
	}
	require.Equalf(t, ReasonActive, c.Reason(), "всплеск в пределах байт — не переполнение")
	for i := range partition {
		require.Equalf(t, body(i), next(t, c).GetBody(), "всплеск доходит целиком и по порядку")
	}
}

// Очередь, выросшая под всплеск, опустев, отпускает свой массив: соединение,
// получившее партию в тысячу сообщений, иначе держало бы массив указателей до
// конца жизни. Малый массив (retainedQueue) остаётся: поток по сообщению не
// выделяет его на каждой доставке.
func TestDrainedQueueReleasesBurstArray(t *testing.T) {
	h := New(Options{})
	rcpt := []channel.Ref{privateRef(t, privA)}
	c := h.Add(tenantA, rcpt, noLimit)

	h.Broadcast(tenantA, rcpt, message("одно"))
	next(t, c)
	assert.Positivef(t, cap(c.queue), "малый массив очереди остаётся соединению")

	for i := range 1000 {
		h.Broadcast(tenantA, rcpt, message(body(i)))
	}
	for range 1000 {
		next(t, c)
	}
	assert.LessOrEqualf(
		t,
		cap(c.queue),
		retainedQueue,
		"массив, выросший под всплеск, отпускается, когда очередь опустела",
	)
}

// Сигнал Ready с одним местом не теряет сообщений. Потребитель, который ждёт
// его перед каждым Take, как писатель WebSocket, получает всё, сколько бы
// сообщений ни пришло под одним взводом: Take, оставив в очереди ещё, взводит
// сигнал снова.
func TestReadySignalsEveryQueuedMessage(t *testing.T) {
	h := New(Options{})
	rcpt := []channel.Ref{privateRef(t, privA)}
	c := h.Add(tenantA, rcpt, noLimit)

	const queued = 3
	for i := range queued {
		h.Broadcast(tenantA, rcpt, message(body(i)))
	}
	for i := range queued {
		select {
		case <-c.Ready():
		case <-time.After(time.Second):
			t.Fatalf("сигнал о сообщении %d не взведён, хотя в очереди их %d", i+1, c.Queued())
		}
		o := c.Take()
		require.NotNilf(t, o, "по сигналу в очереди обязано лежать сообщение %d", i+1)
		c.Release(o)
		assert.Equalf(t, body(i), o.Message.GetBody(), "сообщения приходят по порядку рассылки")
	}
}

// Потребитель, постоянно отстающий на несколько сообщений (писатель
// WebSocket, который не успевает обнулить очередь), не растит массив очереди:
// прочитанный префикс сдвигается (compact), и размер массива задаёт длина
// очереди независимо от числа сообщений потока. Предел max_buffer_bytes такой
// рост не ограничивает.
func TestLaggingConsumerKeepsQueueArrayBounded(t *testing.T) {
	for _, lag := range []int{1, 100} {
		h := New(Options{})
		rcpt := []channel.Ref{privateRef(t, privA)}
		c := h.Add(tenantA, rcpt, noLimit)
		for i := range lag {
			h.Broadcast(tenantA, rcpt, message(body(i)))
		}
		const stream = 100_000
		for i := range stream {
			h.Broadcast(tenantA, rcpt, message(body(i)))
			o := c.Take()
			require.NotNilf(t, o, "отставание %d, сообщение %d: в очереди обязано быть сообщение", lag, i)
			c.Release(o)
		}
		require.Equalf(t, lag, c.Queued(), "отставание держится на %d сообщениях", lag)
		c.mu.Lock()
		capacity := cap(c.queue)
		c.mu.Unlock()
		assert.LessOrEqualf(t, capacity, max(retainedQueue, 4*lag),
			"отставание %d, %d сообщений потока: массив очереди обязан быть по длине очереди, а не по потоку", lag, stream)
	}
}

// Массив, выросший под всплеск, сжимается, когда отставание сократилось, хотя
// очередь так и не опустела.
func TestQueueArrayShrinksAfterBurstWithoutEmptying(t *testing.T) {
	h := New(Options{})
	rcpt := []channel.Ref{privateRef(t, privA)}
	c := h.Add(tenantA, rcpt, noLimit)
	for i := range 1000 {
		h.Broadcast(tenantA, rcpt, message(body(i)))
	}
	for i := range 10_000 {
		h.Broadcast(tenantA, rcpt, message(body(i)))
		for c.Queued() > 1 {
			c.Release(c.Take())
		}
	}
	c.mu.Lock()
	capacity := cap(c.queue)
	c.mu.Unlock()
	assert.LessOrEqualf(t, capacity, retainedQueue,
		"всплеск в тысячу вычитан до одного сообщения: массив обязан сжаться, а не держать тысячу мест")
}
