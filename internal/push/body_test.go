package push

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// forgingBody — тело, которое в легаси-кадре даёт второй ключ mid: кадр
// становится `{…,"mid":"<настоящий>",…,"text":1,"mid":"9…9"}`, и JSON.parse
// подписчика берёт последний (СК-23).
const forgingBody = `1,"mid":"99999999999999999999999999"`

// Тело недоверенной публикации обязано быть одним JSON-значением (ADR-0057):
// в легаси-кадр оно подставляется сырым, и иное тело дописало бы кадру свои
// поля. Значение — любое, не только объект: pull.js шлёт JSON.stringify, а
// строка JSON и пробелы вокруг значения для JSON.parse — одно значение.
func TestPrepareRefusesUntrustedBodyThatIsNotOneJSONValue(t *testing.T) {
	tests := []struct {
		name string
		body string
		ok   bool
	}{
		{name: "объект", body: `{"module_id":"im","command":"ping"}`, ok: true},
		{name: "строка JSON", body: `"abc"`, ok: true},
		{name: "число", body: `1`, ok: true},
		{name: "пробелы вокруг значения", body: " \t\r\n[1,\"два\"] \n", ok: true},
		{name: "второй ключ mid в кадре", body: forgingBody},
		{name: "два значения подряд", body: `{"n":1}{"n":2}`},
		{name: "не JSON", body: "не json"},
		{name: "пустое тело", body: ""},
		{name: "незакрытый объект", body: `{"n":1`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core := newCore(t, Options{})
			b := batch(incoming(message(tt.body, 60, publicReceiver(t, chanPublic))))

			plan, err := core.Prepare(request(t, Untrusted, b))

			if tt.ok {
				require.NoErrorf(t, err, "тело %q — одно JSON-значение и обязано приниматься", tt.body)
				assert.Zerof(t, plan.NotJSON(), "у принятого батча с телом %q нет сообщений не JSON", tt.body)
				return
			}
			require.ErrorIsf(t, err, ErrBodyNotJSON,
				"тело %q — не одно JSON-значение: недоверенному обязан быть отказ", tt.body)
			assert.Equalf(t, protocol.CodeWrongRequestData, codeOf(t, err), "отказ отвечает кодом 4013")
			if tt.body != "" {
				assert.NotContainsf(t, err.Error(), tt.body, "тело клиента в текст отказа не идёт (NFR-22): %v", err)
			}
		})
	}
}

// Доверенному /pub/ тело не JSON публикуется как есть (ADR-0017): отказа нет,
// а план считает такие сообщения — по ним транспорт пишет предупреждение FR-23.
func TestTrustedBodyThatIsNotOneJSONValueIsCountedNotRefused(t *testing.T) {
	core := newCore(t, Options{})
	b := batch(
		incoming(
			message(forgingBody, 60, privateReceiver(t, chanPrivate)),
			message(`{"n":1}`, 60, privateReceiver(t, chanPrivate)),
		),
		incoming(message("не json", 60, privateReceiver(t, chanPrivate))),
	)

	plan, err := core.Prepare(request(t, Trusted, b))

	require.NoErrorf(t, err, "доверенному тело не JSON не отказ: оно публикуется как есть")
	assert.Equalf(t, 2, plan.NotJSON(), "план считает сообщения не JSON во всех запросах батча")
}

// Проверка тела — последняя: беда, которую отверг бы оригинал, отвечает его
// кодом, и 4013 за тело достаётся недоверенному только там, где оригинал
// сообщение принял бы (ADR-0057).
func TestBodyCheckComesAfterChecksOfOriginal(t *testing.T) {
	const notJSON = "не json"
	tooMany := make([]*pb.IncomingMessage, testLimits().MaxMessagesPerRequest+1)
	for i := range tooMany {
		tooMany[i] = message(notJSON, 60, publicReceiver(t, chanPublic))
	}
	tests := []struct {
		name  string
		batch *pb.RequestBatch
		want  protocol.Code
	}{
		{
			name:  "приватный получатель",
			batch: batch(incoming(message(notJSON, 60, privateReceiver(t, chanPrivate)))),
			want:  protocol.CodePrivateChannelNotAllowed,
		},
		{
			name:  "получатель без подписи",
			batch: batch(incoming(message(notJSON, 60, &pb.Receiver{Id: idBytes(t, chanPublic)}))),
			want:  protocol.CodeInvalidChannelSignature,
		},
		{name: "сообщений больше предела", batch: batch(incoming(tooMany...)), want: protocol.CodeTooManyMessages},
		{
			name:  "serverStats следом",
			batch: batch(incoming(message(notJSON, 60, publicReceiver(t, chanPublic))), serverStats()),
			want:  protocol.CodeCommandNotAllowed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core := newCore(t, Options{})

			_, err := core.Prepare(request(t, Untrusted, tt.batch))

			assert.Equalf(t, tt.want, codeOf(t, err), "беда, которую отверг бы оригинал, отвечает его кодом: %v", err)
			assert.NotErrorIsf(t, err, ErrBodyNotJSON, "тело проверяется после проверок оригинала: %v", err)
		})
	}
}

// Проверка тела копирует его не больше одного раза. На Go 1.27 json.Valid идёт
// через encoding/json v2, срез []byte(тело) уходит в кучу, и одна копия на
// сообщение при публикации принята (ADR-0063); на Go 1.26 копии не было
// (СК-208). Тело доходит до мегабайта (max_payload), и вторая копия — ещё
// мегабайт на публикацию, в том числе на текстовом /pub/ портала. Страж:
// правка, добавившая копию тела на пути проверки, видна здесь; убрать и
// единственную — место для оптимизации (СК-601).
func TestBodyCheckCopiesBodyAtMostOnce(t *testing.T) {
	const size = 1 << 20
	core := newCore(t, Options{})
	req := request(
		t,
		Untrusted,
		batch(incoming(message(`"`+strings.Repeat("x", size)+`"`, 60, publicReceiver(t, chanPublic)))),
	)
	_, err := core.Prepare(req)
	require.NoErrorf(t, err, "тело — одно JSON-значение и обязано приниматься")

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err = core.Prepare(req)
	runtime.ReadMemStats(&after)

	require.NoErrorf(t, err, "тело — одно JSON-значение и обязано приниматься")
	assert.Lessf(t, after.TotalAlloc-before.TotalAlloc, uint64(size+size/4),
		"проверка тела в %d КиБ выделила %d КиБ: тело копируется дважды (принята одна копия — ADR-0063, СК-601)",
		size>>10, (after.TotalAlloc-before.TotalAlloc)>>10)
}

// BenchmarkPrepareBody — цена проверки батча доверенного /pub/ из одного
// сообщения, тело которого — строка JSON в 1 КиБ, 64 КиБ и 1 МиБ: проверка
// тела (json.Valid) в нём главная часть. Цифры go1.26.10 против go1.27 — в
// ADR-0063.
func BenchmarkPrepareBody(b *testing.B) {
	for _, bc := range []struct {
		name string
		size int
	}{
		{"1KiB", 1 << 10},
		{"64KiB", 64 << 10},
		{"1MiB", 1 << 20},
	} {
		b.Run(bc.name, func(b *testing.B) {
			core := newCore(b, Options{})
			body := `"` + strings.Repeat("x", bc.size-2) + `"`
			req := request(b, Trusted, batch(incoming(message(body, 60, privateReceiver(b, chanPrivate)))))
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				plan, err := core.Prepare(req)
				if err != nil || plan.NotJSON() != 0 {
					b.Fatalf("тело в %d байт — одно JSON-значение и обязано приниматься: %v", len(body), err)
				}
			}
		})
	}
}
