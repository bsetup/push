package transport

import (
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Фазз-цели аудита П11 (docs/plans/02-audit.md). Две из трёх — дифференциальные:
// решение транспорта сверяется с эталоном оригинала, выписанным здесь по
// спецификации ECMAScript и WHATWG URL, — node и bx-push-server в тесте не
// поднимаются. Расхождения, которые они нашли (аудит П11-13, П2-07), исправлены
// шагом 24 и остались затравками. Обычный go test прогоняет цели на затравках
// и корпусе testdata/fuzz; поиском занимается make fuzz.

// jsParseIntExpiry — эталон разбора message-expiry оригинала:
// parseInt(value, 10) со срезом по message_ttl. Строка заголовка в node —
// latin1, пробельные символы JS среди latin1: TAB, LF, VT, FF, CR, SP, NBSP.
func jsParseIntExpiry(raw string, ttl float64) uint32 {
	i := 0
	isWS := func(c byte) bool {
		return c == 0x09 || c == 0x0a || c == 0x0b || c == 0x0c || c == 0x0d || c == 0x20 || c == 0xa0
	}
	for i < len(raw) && isWS(raw[i]) {
		i++
	}
	neg := false
	if i < len(raw) && (raw[i] == '+' || raw[i] == '-') {
		neg = raw[i] == '-'
		i++
	}
	start := i
	v := 0.0
	for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
		v = v*10 + float64(raw[i]-'0')
		i++
	}
	if i == start || neg || v <= 0 { // NaN, отрицательное или ноль — эфемерное сообщение
		return 0
	}
	return uint32(math.Min(v, ttl))
}

// Разбор message-expiry совпадает с parseInt оригинала (FR-29,
// docs/compatibility.md §2.2) на всём, что net/http пропускает в значение
// заголовка.
func FuzzParseExpiryVsJS(f *testing.F) {
	for _, s := range []string{"3600", "3600abc", "+60", "-60", "", "0", "99999999999999999",
		"1e3", "0x10", "\xa010", "+-1", "4294967296"} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		// net/http снимает SP и HTAB по краям значения и отвергает управляющие
		// символы — такого заголовка обработчик не увидит.
		if raw != strings.Trim(raw, " \t") {
			return
		}
		for _, c := range []byte(raw) {
			if (c < 0x20 && c != '\t') || c == 0x7f {
				return
			}
		}
		const ttl = 86400
		got := min(parseExpiry(raw), ttl)
		if want := jsParseIntExpiry(raw, ttl); got != want {
			t.Fatalf("message-expiry %q: у нас %d, у parseInt оригинала %d", raw, got, want)
		}
	})
}

// whatwgGet — эталон чтения параметра оригинала: URLSearchParams.get поверх
// request.url.split('?')[1].
func whatwgGet(target, key string) (string, bool) {
	parts := strings.Split(target, "?")
	if len(parts) < 2 {
		return "", false
	}
	for _, pair := range strings.Split(parts[1], "&") {
		if pair == "" {
			continue
		}
		k, v, _ := strings.Cut(pair, "=")
		if whatwgDecode(k) == key {
			return whatwgDecode(v), true
		}
	}
	return "", false
}

// whatwgDecode — percent-decoding по WHATWG: «+» — пробел, битая
// последовательность остаётся как есть, невалидный UTF-8 заменяется U+FFFD.
// Замена здесь грубее WHATWG: strings.ToValidUTF8 сводит подряд идущий мусор
// в один U+FFFD, а декодер WHATWG ставит его на каждую максимальную неполную
// последовательность («%80%80» — два). Поэтому сверка сводит повторы замен и в
// производственном значении (sameText), а число замен держат векторы Node в
// TestSearchParamsFollowURLSearchParams.
func whatwgDecode(s string) string {
	s = strings.ReplaceAll(s, "+", " ")
	var b []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHexDigit(s[i+1]) && isHexDigit(s[i+2]) {
			b = append(b, hexValue(s[i+1])<<4|hexValue(s[i+2]))
			i += 2
			continue
		}
		b = append(b, s[i])
	}
	return strings.ToValidUTF8(string(b), string(utf8.RuneError))
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func hexValue(c byte) byte {
	switch {
	case c >= 'a':
		return c - 'a' + 10
	case c >= 'A':
		return c - 'A' + 10
	}
	return c - '0'
}

var fuzzMidRe = regexp.MustCompile(`^[0-9]{26}$`)

// sameText сравнивает значения, сведя подряд идущие U+FFFD в один (whatwgDecode).
func sameText(a, b string) bool {
	collapse := func(s string) string {
		for strings.Contains(s, "\uFFFD\uFFFD") {
			s = strings.ReplaceAll(s, "\uFFFD\uFFFD", "\uFFFD")
		}
		return s
	}
	return collapse(a) == collapse(b)
}

// Решения подписки по query — режим binaryMode, наличие и значение курсора
// mid, приём CHANNEL_ID — совпадают с оригиналом (docs/compatibility.md §5):
// производственный разбор (searchParams) сверяется с эталоном URLSearchParams,
// выписанным выше независимо от него. Затравки — расхождения, найденные этой
// целью до шага 24: второй «?», «;» и битый «%» перед одноимённым параметром,
// курсор из одних нулей (аудит П11-13, П2-07).
func FuzzQueryDecisions(f *testing.F) {
	f.Add("CHANNEL_ID=aa000000000000000000000000000001&binaryMode=true&mid=17858749350000000000000003")
	f.Add("CHANNEL_ID=aa000000000000000000000000000001?x&mid=17858749350000000000000003")
	f.Add("mid=1;&mid=17858749350000000000000003")
	f.Add("mid=1785874935000000000000000%zz&mid=17858749350000000000000003")
	f.Add("mid=00000000000000000000000000")
	f.Add("binaryMode=tru%65&binaryMode=true")

	v, err := channel.NewVerifier("sha1", []byte("k"))
	if err != nil {
		f.Fatalf("конструктор Verifier: %v", err)
	}
	discard := slog.New(slog.DiscardHandler)

	f.Fuzz(func(t *testing.T, q string) {
		for _, c := range []byte(q) {
			if c <= 0x20 || c >= 0x7f {
				// Такой request-target отвергает разборщик (parser.go), как и
				// Node. «#» оба пропускают: он остаётся частью значения.
				return
			}
		}
		target := "/bitrix/sub/?" + q
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/bitrix/sub/", nil)
		r.RequestURI = target
		params := searchParams(r)

		jsBin, _ := whatwgGet(target, "binaryMode")
		if binaryMode(r) != (jsBin == "true") {
			t.Fatalf("binaryMode расходится: у нас %v, у оригинала %q (query %q)", binaryMode(r), jsBin, q)
		}

		jsMid, ok := whatwgGet(target, "mid")
		jsHas := ok && fuzzMidRe.MatchString(jsMid)
		cursor := parseCursor(params.Get(paramMessageID), discard)
		if jsHas != (cursor != nil) {
			t.Fatalf("наличие курсора расходится: у нас %v (%q), у оригинала %v (%q), query %q",
				cursor != nil, params.Get(paramMessageID), jsHas, jsMid, q)
		}
		if jsHas {
			want, parseErr := protocol.ParseMessageID(jsMid)
			if parseErr != nil || *cursor != want {
				t.Fatalf("курсор расходится: у нас %s, у оригинала %s", *cursor, jsMid)
			}
		}

		jsCh, _ := whatwgGet(target, "CHANNEL_ID")
		if got := params.Get(paramChannelID); !sameText(got, jsCh) {
			t.Fatalf("CHANNEL_ID расходится: у нас %q, у оригинала %q (query %q)", got, jsCh, q)
		}
		_, errGo := v.ParseChannelID(params.Get(paramChannelID), false)
		_, errJS := v.ParseChannelID(jsCh, false)
		if (errGo == nil) != (errJS == nil) {
			t.Fatalf("приём CHANNEL_ID расходится: у нас %q, у оригинала %q (query %q)", params.Get(paramChannelID), jsCh, q)
		}
	})
}

// Маршрут /rest/ на любом теле и любом добавочном параметре отвечает одним из
// статусов контракта, а не 500 и не паникой (docs/compatibility.md §4.3).
func FuzzRestEndToEnd(f *testing.F) {
	frame := func(b *pb.RequestBatch) []byte {
		raw, err := proto.Marshal(b)
		if err != nil {
			f.Fatalf("затравка не кодируется: %v", err)
		}
		return raw
	}
	f.Add(frame(&pb.RequestBatch{Requests: []*pb.Request{{Command: &pb.Request_IncomingMessages{
		IncomingMessages: &pb.IncomingMessagesRequest{Messages: []*pb.IncomingMessage{{
			Receivers: []*pb.Receiver{{Id: []byte{0xbb, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2}}},
			Body:      "{}", Expiry: 60,
		}}}}}}}), "")
	f.Add(frame(&pb.RequestBatch{Requests: []*pb.Request{{Command: &pb.Request_ChannelStats{
		ChannelStats: &pb.ChannelStatsRequest{Channels: []*pb.ChannelId{{Id: make([]byte, 16), IsPrivate: true}}}}}}}), "binaryMode=true")
	f.Add([]byte("garbage"), "token=x")
	f.Add([]byte{}, "jsonRpc=true")

	f.Fuzz(func(t *testing.T, body []byte, extra string) {
		for _, c := range []byte(extra) {
			if c <= 0x20 || c >= 0x7f || c == '#' {
				// Байты вне 0x21–0x7E отвергает разборщик (parser.go). «#» сервер
				// и Node пропускают, но запрос здесь собирает клиент Go, а он
				// отрезает «#…» как фрагмент: такая добавка до сервера не дошла
				// бы той, что сгенерирована.
				return
			}
		}
		h := newFullHarness(t)
		target := restTarget(channelPair(t, chanPrivate, chanPublic))
		if extra != "" {
			target += "&" + extra
		}
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader(string(body)))
		if err != nil {
			return
		}

		resp := h.do(r)
		switch resp.StatusCode {
		case http.StatusOK, http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusTooManyRequests:
		default:
			t.Fatalf("статус %d на /rest/ вне контракта (добавка %q, тело %x)", resp.StatusCode, extra, body)
		}
	})
}
