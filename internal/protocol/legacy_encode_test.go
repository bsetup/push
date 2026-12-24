package protocol

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Эталон снят со стенда: site/content/docs/compatibility/formats.md §6.2.
const (
	labBody     = `{"module_id":"im","command":"ping","params":{"n":1}}`
	labDelivery = 1785874990039
	labLegacy   = `#!NGINXNMS!#{"id":3,"mid":"17858749350000000000000003","channel":"-","tag":"039",` +
		`"time":"Tue, 04 Aug 2026 20:23:10 GMT","text":{"module_id":"im","command":"ping","params":{"n":1}}}#!NGINXNME!#`
)

func fixedClock(ms int64) func() time.Time {
	return func() time.Time { return time.UnixMilli(ms) }
}

func steppingClock(startMS, stepMS int64) func() time.Time {
	calls := int64(0)
	return func() time.Time {
		t := time.UnixMilli(startMS + calls*stepMS)
		calls++
		return t
	}
}

func labMessage(t *testing.T) LegacyMessage {
	t.Helper()
	id, err := ParseMessageID(labMID)
	require.NoError(t, err)
	return LegacyMessage{ID: id, Body: labBody}
}

func TestEncodeLegacyMatchesStandCaptureByteForByte(t *testing.T) {
	enc := LegacyEncoder{Now: fixedClock(labDelivery)}

	got := enc.Encode(labMessage(t))

	assert.Equalf(t, labLegacy, got, "легаси-кадр обязан совпасть с эталоном стенда байт-в-байт")
	assert.Truef(t, strings.HasPrefix(got, "#!NGINXNMS!#"), "кадр начинается открывающим маркером")
	assert.Truef(t, strings.HasSuffix(got, "#!NGINXNME!#"), "кадр заканчивается закрывающим маркером")
}

// Проверки smoke.py стенда оригинала: site/content/docs/compatibility/evidence.md §11.
func TestEncodeLegacySatisfiesSmokeScriptAssertions(t *testing.T) {
	enc := LegacyEncoder{Now: fixedClock(labDelivery)}

	text := enc.Encode(labMessage(t))

	require.Truef(t, strings.HasPrefix(text, "#!NGINXNMS!#") && strings.HasSuffix(text, "#!NGINXNME!#"),
		"тело обёрнуто в #!NGINXNMS!# … #!NGINXNME!#: %s", text)

	inner := strings.TrimSuffix(strings.TrimPrefix(text, "#!NGINXNMS!#"), "#!NGINXNME!#")
	var obj map[string]any
	require.NoErrorf(t, json.Unmarshal([]byte(inner), &obj),
		"внутренность обязана быть валидным JSON, раз тело само было JSON: %s", inner)

	assert.ElementsMatchf(t, []string{"id", "mid", "channel", "tag", "time", "text"}, slices.Collect(maps.Keys(obj)),
		"набор полей легаси-формата обязан совпадать с эталоном: %v", obj)

	mid, ok := obj["mid"].(string)
	require.Truef(t, ok, "mid обязан быть строкой, а не числом: %#v", obj["mid"])
	assert.Lenf(t, mid, 26, "mid — 26 символов")
	assert.Truef(t, isDecimal(mid), "mid — только десятичные цифры: %q", mid)
	assert.Equalf(t, "-", obj["channel"], "channel — литерал «-»")

	assert.InDeltaf(t, float64(labMIDCounter), obj["id"], 0, "id — число, а не строка")
}

func TestEncodeLegacyConcatenatesWithoutSeparator(t *testing.T) {
	first := labMessage(t)
	second, err := NewMessageID(time.Unix(labMIDCreated, 0), 4)
	require.NoError(t, err)

	enc := LegacyEncoder{Now: fixedClock(labDelivery)}
	got := enc.Encode(first, LegacyMessage{ID: second, Body: `{"n":2}`})

	assert.Equalf(t, 2, strings.Count(got, "#!NGINXNMS!#"), "два сообщения — два открывающих маркера")
	assert.Equalf(t, 2, strings.Count(got, "#!NGINXNME!#"), "два сообщения — два закрывающих маркера")
	assert.Containsf(t, got, "#!NGINXNME!##!NGINXNMS!#",
		"между кадрами не должно быть ни одного лишнего байта")
	assert.Truef(t, strings.HasPrefix(got, labLegacy),
		"первый кадр обязан совпадать с одиночным эталоном: пачка не меняет кодирование элемента")
}

func TestEncodeLegacyOfNothingIsEmpty(t *testing.T) {
	enc := LegacyEncoder{Now: fixedClock(labDelivery)}

	assert.Emptyf(t, enc.Encode(), "ответ без сообщений — пустая строка, а не пустое обрамление")
	assert.Emptyf(t, enc.Encode([]LegacyMessage{}...), "пустой срез сообщений — тоже пустая строка")
}

func TestEncodeLegacyInsertsBodyRaw(t *testing.T) {
	id, err := ParseMessageID(labMID)
	require.NoError(t, err)

	tests := []struct {
		name string
		body string
	}{
		{name: "готовый JSON-объект остаётся объектом", body: `{"type":"a","params":{"x":1}}`},
		{name: "кавычки не экранируются", body: `{"q":"он сказал \"да\""}`},
		{name: "обратный слэш не удваивается", body: `{"p":"C:\\tmp"}`},
		{name: "тело — не JSON вовсе", body: `просто строка`},
		{name: "тело пустое", body: ``},
		{name: "табуляция между лексемами", body: "{\"a\":\t1}"},
		{name: "решётка, тире и многоточие не у маркера", body: `{"a":"#!NGINX — #тег…"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enc := LegacyEncoder{Now: fixedClock(labDelivery)}

			got := enc.Encode(LegacyMessage{ID: id, Body: tt.body})

			want := `"text":` + tt.body + `}#!NGINXNME!#`
			assert.Truef(t, strings.HasSuffix(got, want),
				"тело обязано подставляться побайтово, без единой правки\nждали хвост: %s\nполучили:   %s", want, got)
		})
	}
}

func TestEncodeLegacyDeliversBodyThatIsNotJSON(t *testing.T) {
	id, err := ParseMessageID(labMID)
	require.NoError(t, err)

	got := LegacyEncoder{Now: fixedClock(labDelivery)}.Encode(LegacyMessage{ID: id, Body: `не json`})

	assert.Containsf(t, got, `"text":не json}`, "сообщение обязано быть доставлено как есть")
}

func TestEncodeLegacyTagAndTimeComeFromDeliveryMoment(t *testing.T) {
	id, err := ParseMessageID(labMID)
	require.NoError(t, err)

	t.Run("часы читаются на каждое сообщение", func(t *testing.T) {
		enc := LegacyEncoder{Now: steppingClock(labDelivery, 1)}

		frames, err := DecodeLegacy(enc.Encode(
			LegacyMessage{ID: id, Body: `{}`},
			LegacyMessage{ID: id, Body: `{}`},
		))
		require.NoError(t, err)
		require.Len(t, frames, 2)

		assert.Equalf(t, "039", frames[0].Tag, "первое сообщение берёт свой момент отдачи")
		assert.Equalf(t, "040", frames[1].Tag, "второе сообщение обязано взять следующий момент, а не первый")
	})

	t.Run("tag — ровно три цифры с ведущими нулями", func(t *testing.T) {
		enc := LegacyEncoder{Now: fixedClock(1785874990007)}

		frames, err := DecodeLegacy(enc.Encode(LegacyMessage{ID: id, Body: `{}`}))
		require.NoError(t, err)

		assert.Equalf(t, "007", frames[0].Tag, "семь миллисекунд дают tag 007, а не 7")
	})

	t.Run("time печатается в UTC независимо от зоны часов", func(t *testing.T) {
		zone := time.FixedZone("UTC+7", 7*60*60)
		enc := LegacyEncoder{Now: func() time.Time { return time.UnixMilli(labDelivery).In(zone) }}

		frames, err := DecodeLegacy(enc.Encode(LegacyMessage{ID: id, Body: `{}`}))
		require.NoError(t, err)

		assert.Equalf(t, "Tue, 04 Aug 2026 20:23:10 GMT", frames[0].Time,
			"формат toUTCString оригинала — это http.TimeFormat в UTC")
	})

	t.Run("без заданных часов кодек берёт системные", func(t *testing.T) {
		before := time.Now().UTC().Truncate(time.Second)

		frames, err := DecodeLegacy(LegacyEncoder{}.Encode(LegacyMessage{ID: id, Body: `{}`}))
		require.NoError(t, err)

		at, err := time.Parse(http.TimeFormat, frames[0].Time)
		require.NoErrorf(t, err, "поле time обязано разбираться как http.TimeFormat: %q", frames[0].Time)
		assert.Falsef(t, at.Before(before), "нулевое значение Now означает системные часы, а не нулевое время")
	})
}

func TestEncodeBytesAllocatesTheStreamOnce(t *testing.T) {
	msgs := make([]LegacyMessage, 100)
	for i := range msgs {
		id, err := NewMessageID(time.Unix(1785874935, 0), uint64(i+1))
		require.NoError(t, err)
		msgs[i] = LegacyMessage{
			ID:   id,
			Body: `{"module_id":"im","command":"message","params":{"text":"` + strings.Repeat("x", 1000) + `"}}`,
		}
	}
	enc := LegacyEncoder{Now: fixedClock(labDelivery)}
	want := enc.Encode(msgs...)

	var got []byte
	allocs := testing.AllocsPerRun(20, func() { got = enc.EncodeBytes(msgs...) })

	assert.Equalf(t, want, string(got), "EncodeBytes обязан давать те же байты, что Encode")
	assert.InDeltaf(
		t,
		1.0,
		allocs,
		0,
		"поток из %d сообщений (%d байт) обязан собираться одним выделением, выделений %.0f",
		len(msgs),
		len(got),
		allocs,
	)
	assert.Equalf(t, len(got), cap(got), "срез потока обязан быть точного размера, без запаса роста: длина %d, ёмкость %d",
		len(got), cap(got))
}
