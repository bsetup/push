package push

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Проверка батча отделена от исполнения и ни одного драйвера не касается:
// именно на это опирается транспорт, отдавая ACK приёма до публикации
// (ADR-0004, docs/compatibility.md §1.4).
func TestPrepareChecksBatchWithoutTouchingDrivers(t *testing.T) {
	store := newFakeStore()
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Hub: h})
	conn := h.Add(testTenant(t).ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	plan, err := core.Prepare(request(t, Trusted,
		batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate))))))
	require.NoErrorf(t, err, "корректный батч обязан проходить проверку")

	assert.Emptyf(t, store.appends(), "проверка батча не обращается к хранилищу")
	assert.Zerof(t, conn.Queued(), "проверка батча не рассылает сообщений подписчикам")

	_, err = plan.Run(t.Context())
	require.NoErrorf(t, err, "проверенный план обязан исполняться")
	assert.Equalf(t, "тело", receive(t, conn).GetBody(), "исполнение плана обязано доставить сообщение")
}

// Ни одна проверка батча не обращается к портам — ни на принятом батче, ни на
// отвергнутом, ни у доверенного, ни у недоверенного источника: отказ обязан
// случиться до первой записи, а ACK приёма — до публикации (ADR-0004). Шпион
// считает обращения, а не их последствия: пустая партия Commit и чтение
// присутствия следов в хранилище не оставляют (аудит П11-12, саботаж S01).
func TestPrepareTouchesNoPort(t *testing.T) {
	tests := map[string]struct {
		trust Trust
		batch *pb.RequestBatch
	}{
		"публикация доверенного":   {trust: Trusted, batch: batch(trustedPublish(t))},
		"публикация недоверенного": {trust: Untrusted, batch: batch(untrustedPublish(t))},
		"статистика каналов":       {trust: Trusted, batch: batch(trustedStats(t))},
		"статистика процессов":     {trust: Trusted, batch: batch(serverStats())},
		"смешанный батч":           {trust: Trusted, batch: batch(trustedPublish(t), trustedStats(t), serverStats())},
		"отказ модели доверия": {
			trust: Untrusted,
			batch: batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate)))),
		},
		"отказ лимита": {trust: Trusted, batch: batch(incoming(message("тело", 60)))},
		"пустой батч":  {trust: Trusted, batch: batch()},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			spy := &portSpy{}
			core := newCore(t, spiedOptions(spy))
			before := spy.calls()

			_, _ = core.Prepare(request(t, tt.trust, tt.batch))

			assert.Equalf(t, before, spy.calls(), "проверка батча не обращается ни к Store, ни к Presence, ни к Bus")
		})
	}
}

// Есть ли по батчу чем ответить — свойство состава команд, а не результата
// исполнения: ответ имеют channelStats и serverStats, публикация — нет
// (docs/compatibility.md §1.4).
func TestPlanKnowsWhetherBatchHasAnswer(t *testing.T) {
	tests := map[string]struct {
		batch *pb.RequestBatch
		want  bool
	}{
		"только публикация":       {batch: batch(trustedPublish(t)), want: false},
		"две публикации":          {batch: batch(trustedPublish(t), trustedPublish(t)), want: false},
		"статистика каналов":      {batch: batch(trustedStats(t)), want: true},
		"статистика процессов":    {batch: batch(serverStats()), want: true},
		"публикация и статистика": {batch: batch(trustedPublish(t), trustedStats(t)), want: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			core := newCore(t, Options{})

			plan, err := core.Prepare(request(t, Trusted, tt.batch))
			require.NoErrorf(t, err, "батч обязан проходить проверку")

			assert.Equalf(t, tt.want, plan.HasAnswer(),
				"наличие ответа по батчу обязано определяться до исполнения")
		})
	}
}

// Отказ случается на проверке, а не на исполнении: транспорт обязан успеть
// отдать код отказа вместо ACK приёма.
func TestPrepareRejectsBeforeExecution(t *testing.T) {
	tests := map[string]struct {
		trust Trust
		batch *pb.RequestBatch
		want  protocol.Code
	}{
		"команда недоступна недоверенному": {
			trust: Untrusted,
			batch: batch(serverStats()),
			want:  protocol.CodeCommandNotAllowed,
		},
		"приватный канал недоверенному": {
			trust: Untrusted,
			batch: batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate)))),
			want:  protocol.CodePrivateChannelNotAllowed,
		},
		"публичный канал без подписи": {
			trust: Untrusted,
			batch: batch(incoming(message("тело", 60, &pb.Receiver{Id: idBytes(t, chanPublic)}))),
			want:  protocol.CodeInvalidChannelSignature,
		},
		"пустой список получателей": {
			trust: Trusted,
			batch: batch(incoming(message("тело", 60))),
			want:  protocol.CodeNoChannelsFound,
		},
		"команда не заполнена": {
			trust: Trusted,
			batch: batch(&pb.Request{}),
			want:  protocol.CodeWrongRequestData,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			store := newFakeStore()
			core := newCore(t, Options{Store: store})

			_, err := core.Prepare(request(t, tt.trust, tt.batch))

			assert.Equalf(t, tt.want, codeOf(t, err), "отказ обязан приходить с проверки батча")
			assert.Emptyf(t, store.appends(), "отвергнутый батч не должен доходить до хранилища")
		})
	}
}

// Отсутствие публичного канала соединения проверяется раньше пустого батча:
// оригинал отвечает 4012 ещё до разбора тела, и приёмочный вектор шлёт на
// /rest/ неразбираемое тело, ожидая именно 4012 (docs/compatibility.md §5.2).
func TestMissingPublicChannelOutranksEmptyBatch(t *testing.T) {
	core := newCore(t, Options{})

	_, err := core.Prepare(PublishRequest{Tenant: testTenant(t), Trust: Untrusted, Batch: batch()})

	assert.Equalf(t, protocol.CodePublicChannelIDRequired, codeOf(t, err),
		"отсутствие публичного канала соединения отвечает раньше пустого батча")
}

// Успешная проверка не обещает успешного исполнения: выдача mid может отказать
// уже после того, как ACK приёма ушёл издателю (ADR-0004).
func TestRunFailsAfterSuccessfulPrepare(t *testing.T) {
	store := newFakeStore()
	store.commitErr = errors.New("хранилище недоступно")
	core := newCore(t, Options{Store: store})

	plan, err := core.Prepare(request(t, Trusted, batch(trustedPublish(t))))
	require.NoErrorf(t, err, "корректный батч обязан проходить проверку и при недоступном хранилище")

	_, err = plan.Run(t.Context())
	assert.Errorf(t, err, "отказ выдачи mid обязан доходить до вызывающего кода исполнением, а не проверкой")
}
