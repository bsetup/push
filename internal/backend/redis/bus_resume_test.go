//go:build backends

package redis

import (
	"strconv"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

// Конверты, опубликованные соседом, пока подписка в разрыве, поток шины
// хранит, и после переподключения драйвер отдаёт их пачкой в отметке Resumed
// — в порядке публикации и без собственных конвертов процесса (ADR-0080,
// FR-38). Соединения процесса после этого остаются: Resync не ставится.
func TestBusResumesAfterBreakWithMissedEnvelopes(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })
	px := newProxy(t, dsn)
	logs := newLogBuffer()

	b := newBreakableBus(t, px, prefix, BusOptions{Logger: logs.logger()})
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")
	sender := newSender(t, dsn, prefix, "host-a-1-a")
	own := newSender(t, dsn, prefix, "host-b-1-b")

	px.Break()
	assert.Truef(t, awaitEnvelope(t, stream, "отметка разрыва").Broken, "первым после разрыва идёт отметка Broken")
	for _, body := range []string{"первое за разрыв", "второе за разрыв"} {
		require.NoErrorf(t, sender.Publish(t.Context(), envelope(body)), "публикация соседа обязана пройти")
	}
	ownEnv := envelope("своё за разрыв")
	ownEnv.Origin = "host-b-1-b"
	require.NoErrorf(t, own.Publish(t.Context(), ownEnv), "публикация от имени процесса обязана пройти")
	require.NoErrorf(t, sender.Publish(t.Context(), envelope("третье за разрыв")), "публикация соседа обязана пройти")
	px.Repair()

	env := awaitEnvelope(t, stream, "отметка восстановления")
	require.Truef(t, env.Resumed, "непрерывность потока за разрыв доказуема: ждали Resumed, пришло %+v", env)
	assert.Falsef(t, env.Resync, "Resumed и Resync взаимоисключают друг друга: %+v", env)
	assert.Equalf(t, []string{"первое за разрыв", "второе за разрыв", "третье за разрыв"}, bodies(env.Missed),
		"пачка пропущенного — конверты соседа в порядке публикации, без собственного (FR-38)")
	rec := logs.record("подписка на шину восстановлена")
	require.NotNilf(t, rec, "дочитанное восстановление обязано оставлять запись info")
	assert.Equalf(t, "INFO", rec["level"], "восстановление с дочитанным — info: %v", rec)
	assert.EqualValuesf(t, 3, rec["missed"], "запись называет число чужих конвертов пачки: %v", rec)

	require.NoErrorf(t, sender.Publish(t.Context(), envelope("после восстановления")), "публикация обязана пройти")
	after := awaitEnvelope(t, stream, "живой конверт после восстановления")
	assert.Equalf(t, "после восстановления", after.Message.GetBody(),
		"после пачки поток идёт дальше живыми конвертами, без повтора пропущенного")
}

// Позиция читателя, пропавшая из потока за разрыв, — непрерывность не
// доказана: после переподключения драйвер ставит Resync, а не Resumed, и
// читает дальше от нового якоря (ADR-0080, ADR-0044). Ключ потока стирается
// командой DEL: для потока это то же, что FLUSHDB или Redis, поднявшийся без
// данных, а FLUSHDB стёр бы ключи тестов соседних пакетов на том же сервере.
func TestBusAfterFlushMarksResync(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })
	px := newProxy(t, dsn)
	logs := newLogBuffer()

	b := newBreakableBus(t, px, prefix, BusOptions{Logger: logs.logger()})
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")
	sender := newSender(t, dsn, prefix, "host-a-1-a")

	px.Break()
	assert.Truef(t, awaitEnvelope(t, stream, "отметка разрыва").Broken, "первым после разрыва идёт отметка Broken")
	require.NoErrorf(t, sender.Publish(t.Context(), envelope("до стирания")), "публикация обязана пройти")
	require.NoErrorf(t, rawClient(t).Del(t.Context(), busStream(prefix)).Err(), "ключ потока обязан стираться")
	require.NoErrorf(t, sender.Publish(t.Context(), envelope("после стирания")), "публикация обязана пройти")
	px.Repair()

	env := awaitEnvelope(t, stream, "отметка восстановления")
	assert.Truef(t, env.Resync, "позиция стёрта вместе с потоком: ждали Resync, пришло %+v", env)
	assert.Falsef(t, env.Resumed, "непрерывность не доказана — Resumed быть не может: %+v", env)
	requireResyncReason(t, logs, "позиция в потоке не найдена")
	require.NoErrorf(t, sender.Publish(t.Context(), envelope("после восстановления")), "публикация обязана пройти")
	assert.Equalf(t, "после восстановления", awaitEnvelope(t, stream, "живой конверт").Message.GetBody(),
		"после Resync чтение идёт от нового якоря: записи до него не отдаются, следующие — доходят")
}

// Позиция, пропавшая из потока при живой связи — ключ стёрт, вытеснен
// (allkeys-lru у Redis bitrix-env) или обрезан за медленным читателем, — тот
// же разрыв: Broken, запись «связь с шиной потеряна» с причиной, затем Resync
// от нового якоря и живые конверты (ADR-0080, п. 8). Посредника нет: связь не
// рвётся ни на миг.
func TestBusLostPositionWithoutBreakMarksResync(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })
	logs := newLogBuffer()
	breaks := &busBreaks{}

	b, err := NewBus(BusOptions{
		DSN: dsn, Origin: "host-b-1-b", KeyPrefix: prefix, Logger: logs.logger(), OnDisconnect: breaks.record,
		ReconnectDelay: 10 * time.Millisecond, ReconnectMaxDelay: 20 * time.Millisecond,
	})
	require.NoErrorf(t, err, "шина обязана открываться")
	t.Cleanup(func() { _ = b.Close() })
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")
	sender := newSender(t, dsn, prefix, "host-a-1-a")

	require.NoErrorf(t, rawClient(t).Del(t.Context(), busStream(prefix)).Err(), "ключ потока обязан стираться")
	require.NoErrorf(t, sender.Publish(t.Context(), envelope("после стирания")), "публикация обязана пройти")

	assert.Truef(t, awaitEnvelope(t, stream, "отметка разрыва").Broken,
		"позиция пропала при живой связи: первой идёт отметка Broken, а не конверт за пропавшей позицией")
	env := awaitEnvelope(t, stream, "отметка восстановления")
	assert.Truef(t, env.Resync, "непрерывность не доказана: ждали Resync, пришло %+v", env)
	rec := logs.record("связь с шиной потеряна")
	require.NotNilf(t, rec, "пропавшая позиция обязана оставлять запись о разрыве (NFR-13)")
	assert.Containsf(t, rec["error"], "позиция в потоке шины не найдена", "запись называет причину: %v", rec)
	assert.Equalf(t, 1, breaks.count(), "разрыв доходит до метрики разрывов шины один раз")
	requireResyncReason(t, logs, "позиция в потоке не найдена")

	require.NoErrorf(t, sender.Publish(t.Context(), envelope("живой")), "публикация обязана пройти")
	assert.Equalf(t, "живой", awaitEnvelope(t, stream, "живой конверт").Message.GetBody(),
		"после Resync чтение идёт от нового якоря")
}

// Пропущенное за разрыв больше одной страницы чтения дочитывается целиком:
// пачка Resumed несёт все конверты по порядку.
func TestBusResumesMoreThanOnePage(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })
	px := newProxy(t, dsn)

	b := newBreakableBus(t, px, prefix, BusOptions{})
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")
	sender := newSender(t, dsn, prefix, "host-a-1-a")

	px.Break()
	assert.Truef(t, awaitEnvelope(t, stream, "отметка разрыва").Broken, "первым после разрыва идёт отметка Broken")
	const total = 2*readCount + 50
	batch := make([]push.Envelope, 0, total)
	want := make([]string, 0, total)
	for i := range total {
		batch = append(batch, envelope(strconv.Itoa(i)))
		want = append(want, strconv.Itoa(i))
	}
	require.NoErrorf(t, sender.Publish(t.Context(), batch...), "пачка из %d конвертов обязана публиковаться", total)
	px.Repair()

	env := awaitEnvelope(t, stream, "отметка восстановления")
	require.Truef(t, env.Resumed, "поток цел: ждали Resumed, пришло Resync=%v", env.Resync)
	assert.Equalf(t, want, bodies(env.Missed), "пачка — все %d пропущенных конвертов по порядку", total)
}

// Поток, обрезанный за позицию читателя, пока тот в разрыве, — тоже Resync:
// записи, которых читатель не прочёл, могли уйти вместе с позицией. Обрезку
// делает сам драйвер издателя по сроку хранения (Retention): каждая его запись
// снимает узлы потока старше срока.
func TestBusTrimmedPastPositionMarksResync(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })
	px := newProxy(t, dsn)
	logs := newLogBuffer()

	b := newBreakableBus(t, px, prefix, BusOptions{Logger: logs.logger()})
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")
	sender, err := NewBus(BusOptions{DSN: dsn, Origin: "host-a-1-a", KeyPrefix: prefix, Retention: time.Millisecond})
	require.NoErrorf(t, err, "шина издателя обязана открываться")
	t.Cleanup(func() { _ = sender.Close() })

	px.Break()
	assert.Truef(t, awaitEnvelope(t, stream, "отметка разрыва").Broken, "первым после разрыва идёт отметка Broken")
	// Тело больше узла потока (stream-node-max-bytes, 4 КиБ): каждая запись
	// встаёт в свой узел, и приблизительная обрезка снимает узел с якорем.
	big := envelope(strings.Repeat("ж", 4096))
	raw := rawClient(t)
	require.Eventuallyf(t, func() bool {
		return sender.Publish(t.Context(), big) == nil && anchors(t.Context(), raw, prefix, "host-b-1-b") == 0
	}, 5*time.Second, 5*time.Millisecond, "записи издателя обязаны обрезать поток старше срока хранения")
	px.Repair()

	env := awaitEnvelope(t, stream, "отметка восстановления")
	assert.Truef(t, env.Resync, "позиция читателя обрезана: ждали Resync, пришло %+v", env)
	requireResyncReason(t, logs, "позиция в потоке не найдена")
}

// Простой дольше срока хранения — не разрыв: по каждому сроку тишины читатель
// ставит якорь и переходит на него, и обрезка его позицию не догоняет. Без
// якорей позиция простоявшего читателя ушла бы с обрезкой, и первая же
// публикация после простоя дала бы ложный Resync.
func TestBusIdleLongerThanRetentionStaysContinuous(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })
	breaks := &busBreaks{}

	b, err := NewBus(BusOptions{
		DSN: dsn, Origin: "host-b-1-b", KeyPrefix: prefix,
		ReadIdle: 5 * time.Millisecond, Retention: 50 * time.Millisecond, OnDisconnect: breaks.record,
	})
	require.NoErrorf(t, err, "шина обязана открываться")
	t.Cleanup(func() { _ = b.Close() })
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")
	raw := rawClient(t)
	first, err := raw.XRangeN(t.Context(), busStream(prefix), "-", "+", 1).Result()
	require.NoErrorf(t, err, "поток шины обязан читаться")
	require.Lenf(t, first, 1, "якорь подписки обязан стоять в потоке")

	require.Eventuallyf(t, func() bool {
		head, err := raw.XRangeN(t.Context(), busStream(prefix), "-", "+", 1).Result()
		return err == nil && len(head) == 1 && head[0].ID != first[0].ID
	}, 10*time.Second, 10*time.Millisecond, "поток простаивающего читателя обязан обрезаться по сроку хранения")

	sender := newSender(t, dsn, prefix, "host-a-1-a")
	require.NoErrorf(t, sender.Publish(t.Context(), envelope("после простоя")), "публикация обязана пройти")
	env := awaitEnvelope(t, stream, "конверт после простоя")
	assert.Equalf(t, "после простоя", env.Message.GetBody(),
		"простой дольше срока хранения не разрыв: первым приходит конверт, а не отметка: %+v", env)
	assert.Zerof(t, breaks.count(), "простой не разрыв: переподключаться нечего")
}

// Пачка пропущенного больше потолка — Resync, а не память без предела
// (ADR-0080, решение (е)): потолок подменён опцией на два конверта.
func TestBusReplayOverLimitMarksResync(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })
	px := newProxy(t, dsn)
	logs := newLogBuffer()

	b := newBreakableBus(t, px, prefix, BusOptions{ReplayEnvelopes: 2, Logger: logs.logger()})
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")
	sender := newSender(t, dsn, prefix, "host-a-1-a")

	px.Break()
	assert.Truef(t, awaitEnvelope(t, stream, "отметка разрыва").Broken, "первым после разрыва идёт отметка Broken")
	for _, body := range []string{"первое", "второе", "третье"} {
		require.NoErrorf(t, sender.Publish(t.Context(), envelope(body)), "публикация обязана пройти")
	}
	px.Repair()

	env := awaitEnvelope(t, stream, "отметка восстановления")
	assert.Truef(t, env.Resync, "три пропущенных конверта при потолке в два: ждали Resync, пришло %+v", env)
	assert.Emptyf(t, env.Missed, "пачка за потолком не отдаётся: %+v", env)
	requireResyncReason(t, logs, "пропущенного за разрыв больше потолка")
}

// Подписка начинается с якоря: конверты, записанные в поток до неё, не
// повторяются — ни на старте процесса, ни после его перезапуска.
func TestBusDoesNotReplayHistoryOnStart(t *testing.T) {
	dsn := requireDSN(t)
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })
	sender := newSender(t, dsn, prefix, "host-a-1-a")
	require.NoErrorf(t, sender.Publish(t.Context(), envelope("история")), "публикация обязана пройти")

	b := newSender(t, dsn, prefix, "host-b-1-b")
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")
	require.NoErrorf(t, sender.Publish(t.Context(), envelope("после подписки")), "публикация обязана пройти")

	assert.Equalf(t, "после подписки", awaitEnvelope(t, stream, "конверт после подписки").Message.GetBody(),
		"история до якоря подписки не повторяется: первым приходит конверт, записанный после неё")
}

// Redis отвергает чтение потока от пустого начала. Поэтому подписка без
// позиции — первая не установилась — не читает поток, а сразу ставит Resync
// от нового якоря (Bus.resume); подставной источник тестов отвечает так же
// (scripted.page).
func TestStreamRangeFromEmptyIDIsRefused(t *testing.T) {
	prefix := testPrefix(t)
	t.Cleanup(func() { dropKeys(t, prefix) })
	raw := rawClient(t)
	require.NoErrorf(t, raw.XAdd(t.Context(), &goredis.XAddArgs{Stream: busStream(prefix), Values: []any{"k", "v"}}).Err(),
		"запись в поток обязана пройти")

	_, err := raw.XRangeN(t.Context(), busStream(prefix), "", "+", 1).Result()

	require.Errorf(t, err, "чтение от пустого начала Redis обязан отвергать")
	assert.Containsf(t, err.Error(), "Invalid stream ID", "отказ — неверный ID потока: %v", err)
}

// requireResyncReason — запись warn о недоказанной непрерывности с причиной,
// начатой want. Запись встаёт раньше отметки Resync, и к её приходу она уже в
// журнале.
func requireResyncReason(t *testing.T, logs *logBuffer, want string) {
	t.Helper()
	rec := logs.record("непрерывность потока шины не доказана: пропущенное за разрыв не дочитано")
	require.NotNilf(t, rec, "Resync обязан оставлять запись warn с причиной (NFR-13)")
	assert.Equalf(t, "WARN", rec["level"], "недоказанная непрерывность — warn: %v", rec)
	assert.Containsf(t, rec["reason"], want, "запись называет причину: %v", rec)
}

// newBreakableBus — шина процесса host-b-1-b через посредника с короткой
// паузой переподключения; поля o, кроме адреса и издателя, — как заданы.
func newBreakableBus(t *testing.T, px *proxy, prefix string, o BusOptions) *Bus {
	t.Helper()
	o.DSN, o.Origin, o.KeyPrefix = px.dsn(), "host-b-1-b", prefix
	if o.ReconnectDelay == 0 {
		o.ReconnectDelay, o.ReconnectMaxDelay = 10*time.Millisecond, 20*time.Millisecond
	}
	b, err := NewBus(o)
	require.NoErrorf(t, err, "шина обязана открываться")
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// newSender — шина издателя напрямую, без посредника и без подписки.
func newSender(t *testing.T, dsn, prefix, origin string) *Bus {
	t.Helper()
	b, err := NewBus(BusOptions{DSN: dsn, Origin: origin, KeyPrefix: prefix})
	require.NoErrorf(t, err, "шина издателя %q обязана открываться", origin)
	t.Cleanup(func() { _ = b.Close() })
	return b
}
