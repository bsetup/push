package protocol

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeLegacyParsesStandCapture(t *testing.T) {
	frames, err := DecodeLegacy(labLegacy)
	require.NoErrorf(t, err, "эталон стенда обязан разбираться")
	require.Lenf(t, frames, 1, "в эталоне ровно один кадр")

	mid, err := ParseMessageID(labMID)
	require.NoError(t, err)

	assert.Equalf(t, uint64(labMIDCounter), frames[0].ID, "поле id — числовое значение последних 16 цифр mid (FR-26)")
	assert.Equalf(t, mid, frames[0].MID, "поле mid — полный идентификатор сообщения")
	assert.Equalf(t, "-", frames[0].Channel, "поле channel — литерал «-», реального канала здесь нет")
	assert.Equalf(t, "039", frames[0].Tag, "поле tag — три последние цифры миллисекунд отдачи")
	assert.Equalf(t, "Tue, 04 Aug 2026 20:23:10 GMT", frames[0].Time, "поле time — момент отдачи в формате toUTCString")
	assert.Equalf(t, labBody, frames[0].Text, "поле text обязано вернуться ровно тем, чем было подставлено")
}

// FR-26: поле id — числовое значение последних 16 цифр mid. У нас это счётчик
// арендатора, но формула разбора та же, что у оригинала.
func TestLegacyIDIsNumericValueOfLastSixteenDigits(t *testing.T) {
	tests := []struct {
		name    string
		counter uint64
	}{
		{name: "счётчик эталона", counter: labMIDCounter},
		{name: "нулевой счётчик", counter: 0},
		{name: "счётчик без ведущих нулей", counter: 1234567890123456},
		{name: "предельный счётчик", counter: 9999999999999999},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, err := NewMessageID(time.Unix(labMIDCreated, 0), tt.counter)
			require.NoError(t, err)

			enc := LegacyEncoder{Now: fixedClock(labDelivery)}
			stream := enc.Encode(LegacyMessage{ID: id, Body: `{}`})

			frames, err := DecodeLegacy(stream)
			require.NoError(t, err)

			assert.Equalf(t, tt.counter, frames[0].ID,
				"id обязан быть числом без ведущих нулей и кавычек: mid=%s", id)
			assert.Truef(t, strings.HasPrefix(stream, `#!NGINXNMS!#{"id":`+strconv.FormatUint(tt.counter, 10)+`,`),
				"поле id печатается десятичным числом без кавычек и ведущих нулей: %s", stream)
		})
	}
}

// Обратное преобразование обязано быть тождественным на всём, что кодек может
// произвести, включая тело, не являющееся JSON. Тело с маркером или переводом
// строки разбирается тоже — в том виде, в каком стоит в кадре: с заменами
// ADR-0062, а не исходным.
func TestDecodeLegacyRoundTrip(t *testing.T) {
	id, err := ParseMessageID(labMID)
	require.NoError(t, err)

	bodies := []struct{ body, text string }{
		{body: labBody, text: labBody},
		{body: `просто строка`, text: `просто строка`},
		{body: ``, text: ``},
		{body: `{"a":"}"}`, text: `{"a":"}"}`},
		{body: "многострочное\nтело", text: "многострочное тело"},
		{body: `{"a":"#!NGINXNME!#"}`, text: `{"a":"` + `\` + `u0023!NGINXNME!#"}`},
	}
	msgs := make([]LegacyMessage, 0, len(bodies))
	for _, b := range bodies {
		msgs = append(msgs, LegacyMessage{ID: id, Body: b.body})
	}

	enc := LegacyEncoder{Now: fixedClock(labDelivery)}
	stream := enc.Encode(msgs...)

	frames, err := DecodeLegacy(stream)
	require.NoErrorf(t, err, "поток из собственного кодировщика обязан разбираться")
	require.Lenf(t, frames, len(bodies), "число кадров обязано совпасть с числом сообщений")

	for i, want := range bodies {
		assert.Equalf(t, want.text, frames[i].Text, "тело сообщения %d обязано вернуться тем, что стоит в кадре", i)
	}
}

// Пустой поток — ноль кадров, а не ошибка: это нормальный ответ на запрос без
// сообщений.
func TestDecodeLegacyOfEmptyStreamIsEmpty(t *testing.T) {
	frames, err := DecodeLegacy("")

	require.NoErrorf(t, err, "пустое тело — это законный ответ, а не ошибка разбора")
	assert.Emptyf(t, frames, "в пустом теле нет кадров")
}

// Разбор строг к обрамлению: мусор между кадрами или оборванный кадр означают
// повреждённый поток, и молчаливо отбрасывать его нельзя (NFR-13).
func TestDecodeLegacyRejectsMalformedStream(t *testing.T) {
	tests := []struct {
		name   string
		stream string
	}{
		{name: "нет открывающего маркера", stream: `{"id":3}#!NGINXNME!#`},
		{name: "нет закрывающего маркера", stream: `#!NGINXNMS!#{"id":3}`},
		{name: "мусор перед кадром", stream: `лишнее` + labLegacy},
		{name: "мусор после кадра", stream: labLegacy + `лишнее`},
		{name: "мусор между кадрами", stream: labLegacy + `,` + labLegacy},
		{name: "поле id не число", stream: strings.Replace(labLegacy, `"id":3`, `"id":"три"`, 1)},
		{name: "поле mid не 26 цифр", stream: strings.Replace(labLegacy, labMID, "123", 1)},
		{name: "переставлены поля", stream: strings.Replace(labLegacy, `"id":3,"mid"`, `"mid2":3,"id"`, 1)},
		{name: "пропало поле channel", stream: strings.Replace(labLegacy, `,"channel":"-"`, ``, 1)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeLegacy(tt.stream)
			assert.Errorf(t, err, "повреждённый поток обязан отвергаться, а не разбираться частично")
		})
	}
}
