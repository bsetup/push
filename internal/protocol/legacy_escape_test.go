package protocol

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// clientSplitRe — регулярка легаси-кодека pull.js
// (/#!NGINXNMS!#(.*?)#!NGINXNME!#/gm, connector/src/codec/legacy.js) на RE2.
// Точка JavaScript не совпадает с терминаторами строки — LF, CR, U+2028 и
// U+2029, — поэтому здесь она — класс символов без них.
var clientSplitRe = regexp.MustCompile(`#!NGINXNMS!#[^\n\r\x{2028}\x{2029}]*?#!NGINXNME!#`)

// clientSplit режет поток так, как его режет браузерный клиент: совпадение
// регулярки без двенадцати символов с каждого края (slice(12, -12)); пустой
// кусок клиент пропускает.
func clientSplit(stream string) []string {
	var pieces []string
	for _, m := range clientSplitRe.FindAllString(stream, -1) {
		if piece := m[12 : len(m)-12]; piece != "" {
			pieces = append(pieces, piece)
		}
	}
	return pieces
}

// decodeJSON разбирает одно значение JSON, числа — как есть: сравнение
// значений не зависит от того, умещается ли число во float64.
func decodeJSON(data string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// clientText — поле text куска кадра так, как его видит клиент после
// JSON.parse.
func clientText(piece string) (any, error) {
	var frame struct {
		Text json.RawMessage `json:"text"`
	}
	if err := json.Unmarshal([]byte(piece), &frame); err != nil {
		return nil, err
	}
	return decodeJSON(string(frame.Text))
}

// legacySplitCases — тела, которые регулярка клиента теряла до экранирования
// (СК-205, СК-602), и тела без особых байтов; same — кадр обязан остаться
// побайтно прежним. Они же — затравки FuzzLegacyFrameSurvivesClientSplit.
var legacySplitCases = []struct {
	name string
	body string
	same bool
}{
	{name: "строка с маркерами внутри", body: `"#!NGINXNME!##!NGINXNMS!#{}#!NGINXNME!#"`},
	{name: "маркеры внахлёст через общую решётку", body: `{"t":"#!NGINXNME!#!NGINXNMS!#"}`},
	{name: "маркер за экранированной обратной косой", body: `{"p":"C:\\#!NGINXNME!#"}`},
	{name: "строка с U+2028 и U+2029", body: "{\"text\":\"a\xe2\x80\xa8b\xe2\x80\xa9c\"}"},
	{name: "переводы строк между лексемами", body: "{\n  \"a\": 1,\r\n  \"b\": [\n    \"x\"\r\n  ]\n}\n"},
	{name: "тело эталона стенда", body: labBody, same: true},
	{name: "кириллица, тире и решётка не у маркера", body: `{"text":"тире — и хештег #!NGINX #1"}`, same: true},
}

// СК-205, СК-602, ADR-0062: клиент режет поток регуляркой, а не разбором JSON.
// Маркер внутри строки тела резал кадр на два, а перевод строки и U+2028/U+2029,
// через которые точка JavaScript не проходит, прятали кадр от регулярки
// целиком. Кадр обязан дойти до клиента ровно одним куском, поле text — тем же
// значением, что тело, а кадр тела без особых байтов — остаться прежним.
func TestLegacyFrameSurvivesClientSplit(t *testing.T) {
	id, err := ParseMessageID(labMID)
	require.NoErrorf(t, err, "mid эталона обязан разбираться")
	enc := LegacyEncoder{Now: fixedClock(labDelivery)}
	head := labLegacy[:strings.Index(labLegacy, `"text":`)+len(`"text":`)]

	for _, tt := range legacySplitCases {
		t.Run(tt.name, func(t *testing.T) {
			frame := enc.Encode(LegacyMessage{ID: id, Body: tt.body})

			pieces := clientSplit(frame)
			require.Lenf(t, pieces, 1, "регулярка клиента обязана найти в кадре ровно один кусок: %q", frame)
			got, err := clientText(pieces[0])
			require.NoErrorf(t, err, "кусок кадра обязан разбираться JSON.parse клиента: %q", pieces[0])
			want, err := decodeJSON(tt.body)
			require.NoErrorf(t, err, "тело случая обязано быть JSON: %q", tt.body)
			assert.Equalf(t, want, got, "поле text у клиента обязано совпасть с телом по значению: кадр %q", frame)
			if tt.same {
				assert.Equalf(t, head+tt.body+"}"+LegacyEnd, frame,
					"тело без особых байтов обязано подставляться побайтово, как прежде")
			}
		})
	}
}

// Докачка отдаёт кадры подряд, без разделителя: экранированный кадр не задевает
// соседей, и клиент получает каждое сообщение потока по порядку.
func TestLegacyStreamOfEscapedFramesSplitsPerMessage(t *testing.T) {
	msgs := make([]LegacyMessage, 0, len(legacySplitCases))
	for i, tt := range legacySplitCases {
		id, err := NewMessageID(time.Unix(labMIDCreated, 0), uint64(i+1))
		require.NoErrorf(t, err, "mid сообщения %d обязан собираться", i+1)
		msgs = append(msgs, LegacyMessage{ID: id, Body: tt.body})
	}
	stream := LegacyEncoder{Now: fixedClock(labDelivery)}.Encode(msgs...)

	pieces := clientSplit(stream)
	require.Lenf(t, pieces, len(msgs), "клиент обязан получить по куску на сообщение: %q", stream)
	for i, piece := range pieces {
		got, err := clientText(piece)
		require.NoErrorf(t, err, "кусок %d (%s) обязан разбираться: %q", i, legacySplitCases[i].name, piece)
		want, err := decodeJSON(msgs[i].Body)
		require.NoErrorf(t, err, "тело случая %s обязано быть JSON", legacySplitCases[i].name)
		assert.Equalf(t, want, got, "сообщение %d потока (%s) пришло не тем значением", i, legacySplitCases[i].name)
	}
}

// ADR-0062: замены — ровно шесть ASCII-символов JSON-escape для решётки маркера
// и для U+2028/U+2029 и пробел вместо LF и CR; прочие байты тела, в том числе
// решётка не у маркера, не меняются. Ожидание собрано из ASCII явно: escape,
// декодированный в сам символ при правке исходника, этот тест ловит.
func TestLegacyEscapesExactBytes(t *testing.T) {
	id, err := ParseMessageID(labMID)
	require.NoErrorf(t, err, "mid эталона обязан разбираться")
	const bs = `\`
	body := "{\"m\":\"#!NGINXNMS!#\xe2\x80\xa8#\xe2\x80\xa9\",\r\n\"n\":\"#1\"}"
	want := `{"m":"` + bs + `u0023!NGINXNMS!#` + bs + `u2028#` + bs + `u2029",  "n":"#1"}`

	frames, err := DecodeLegacy(LegacyEncoder{Now: fixedClock(labDelivery)}.Encode(LegacyMessage{ID: id, Body: body}))
	require.NoErrorf(t, err, "кадр собственного кодировщика обязан разбираться")
	require.Lenf(t, frames, 1, "одно сообщение — один кадр")

	assert.Equalf(t, want, frames[0].Text, "замены в теле кадра обязаны быть ровно такими")
	assert.Lenf(t, frames[0].Text, len(body)+5+3+3,
		"рост тела: +5 на маркер, +3 на U+2028 и на U+2029, LF и CR — без роста")
}

// ADR-0062, «Решение»: тело не JSON (только у доверенного /pub/) замены могут
// сделать JSON. Сырой LF внутри строки и обратная косая перед маркером или
// разделителем строк раньше теряли кадр целиком, теперь он доходит — но с
// изменённым значением. Тест закрепляет это следствие, а не обещание значения.
func TestLegacyEscapesMakeSomeBodiesThatAreNotJSONParse(t *testing.T) {
	id, err := ParseMessageID(labMID)
	require.NoErrorf(t, err, "mid эталона обязан разбираться")
	enc := LegacyEncoder{Now: fixedClock(labDelivery)}
	const bs = `\`

	tests := []struct {
		name string
		body string
		want any
	}{
		{name: "сырой LF внутри строки", body: "{\"a\":\"x\ny\"}", want: map[string]any{"a": "x y"}},
		{name: "обратная косая перед маркером", body: `"` + bs + `#!NGINXNME!#"`, want: bs + "u0023!NGINXNME!#"},
		{name: "обратная косая перед U+2028", body: "\"" + bs + "\xe2\x80\xa8\"", want: bs + "u2028"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Falsef(t, json.Valid([]byte(tt.body)), "тело случая обязано не быть JSON: %q", tt.body)

			pieces := clientSplit(enc.Encode(LegacyMessage{ID: id, Body: tt.body}))
			require.Lenf(t, pieces, 1, "кадр обязан дойти до клиента одним куском")
			got, err := clientText(pieces[0])
			require.NoErrorf(t, err, "после замен кусок разбирается JSON.parse клиента: %q", pieces[0])
			assert.Equalf(t, tt.want, got, "значение у клиента — тело с заменами, а не исходное")
		})
	}
}

// benchBody — JSON-массив строк ровно в 1 КиБ: элемент item с разделителем sep
// повторяется, остаток добивается последней строкой из «x».
func benchBody(b *testing.B, item, sep string) string {
	b.Helper()
	const size, frame = 1024, len(`[""]`)
	unit := item + sep
	n := (size - frame) / len(unit)
	body := "[" + strings.Repeat(unit, n) + `"` + strings.Repeat("x", size-frame-n*len(unit)) + `"]`
	if len(body) != size || !json.Valid([]byte(body)) {
		b.Fatalf("тело бенчмарка обязано быть JSON ровно в %d байт: %d байт, %q", size, len(body), body)
	}
	return body
}

// BenchmarkEncodeBytes — цена кадра с телом в 1 КиБ: без особых байтов (быстрый
// путь — проверка и одно копирование) и с ними (копирование кусками между
// заменами). Цифры до и после экранирования — в ADR-0062.
func BenchmarkEncodeBytes(b *testing.B) {
	id, err := ParseMessageID(labMID)
	if err != nil {
		b.Fatalf("mid эталона обязан разбираться: %v", err)
	}
	enc := LegacyEncoder{Now: fixedClock(labDelivery)}
	for _, bc := range []struct{ name, body string }{
		{"без-особых", benchBody(b, `"Привет, мир! Сообщение чата"`, ",")},
		{"с-особыми", benchBody(b, "\"тире — маркер #!NGINXNME!# и \xe2\x80\xa8\"", ",\r\n")},
	} {
		b.Run(bc.name, func(b *testing.B) {
			m := LegacyMessage{ID: id, Body: bc.body}
			b.SetBytes(int64(len(bc.body)))
			b.ReportAllocs()
			var out []byte
			for b.Loop() {
				out = enc.EncodeBytes(m)
			}
			if !bytes.HasSuffix(out, []byte(LegacyEnd)) {
				b.Fatalf("кадр не закрыт маркером: %q", out)
			}
		})
	}
}
