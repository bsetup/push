package protocol

import (
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"bsetup-push/internal/protocol/pb"
)

var fuzzMidRe = regexp.MustCompile(`^[0-9]{26}$`)

func signum(x int) int {
	switch {
	case x < 0:
		return -1
	case x > 0:
		return 1
	}
	return 0
}

func FuzzParseMessageID(f *testing.F) {
	f.Add("17858749350000000000000003", "17858749350000000000000004")
	f.Add("0000000000000000000000000a", "")
	f.Add("1785874935000000000000000", "178587493500000000000000033")

	f.Fuzz(func(t *testing.T, a, b string) {
		ia, ea := ParseMessageID(a)
		if (ea == nil) != fuzzMidRe.MatchString(a) {
			t.Fatalf("ParseMessageID(%q): ошибка %v расходится с грамматикой ^[0-9]{26}$", a, ea)
		}
		if ea != nil {
			return
		}
		if ia.String() != a {
			t.Fatalf("круг строка → mid → строка: %q стал %q", a, ia.String())
		}
		ib, err := MessageIDFromBytes(ia.Bytes())
		if err != nil || ib != ia {
			t.Fatalf("круг mid → байты → mid не сошёлся для %q: %v", a, err)
		}
		re, err := NewMessageID(ia.Created(), ia.Counter())
		if err != nil || re != ia {
			t.Fatalf("NewMessageID(Created, Counter) дал %s вместо %q: %v", re, a, err)
		}

		jb, eb := ParseMessageID(b)
		if eb != nil {
			return
		}
		if signum(ia.Compare(jb)) != signum(strings.Compare(a, b)) {
			t.Fatalf("порядок mid расходится с порядком строк: %q и %q", a, b)
		}
	})
}

func FuzzMessageIDFromBytes(f *testing.F) {
	f.Add([]byte{0x17, 0x85, 0x87, 0x49, 0x35, 0, 0, 0, 0, 0, 0, 0, 0x03})
	f.Add([]byte{0x1a, 0x85, 0x87, 0x49, 0x35, 0, 0, 0, 0, 0, 0, 0, 0x03})
	f.Add([]byte{0x17, 0x85, 0x87, 0x49, 0x35, 0, 0, 0, 0, 0, 0, 0x90, 0x99})

	f.Fuzz(func(t *testing.T, b []byte) {
		id, err := MessageIDFromBytes(b)
		valid := len(b) == 13
		for _, c := range b {
			if c>>4 > 9 || c&0xf > 9 {
				valid = false
			}
		}
		if (err == nil) != valid {
			t.Fatalf(
				"MessageIDFromBytes(%x): ошибка %v, а байты %s",
				b,
				err,
				map[bool]string{true: "годны", false: "негодны"}[valid],
			)
		}
		if err != nil {
			return
		}
		back, err := ParseMessageID(id.String())
		if err != nil || back != id {
			t.Fatalf("круг байты → строка → mid не сошёлся для %x: %v", b, err)
		}
	})
}

func FuzzNewMessageID(f *testing.F) {
	f.Add(int64(1785874935), uint64(3))
	f.Add(int64(9999999999), uint64(9999999999999999))
	f.Add(int64(-1), uint64(0))

	f.Fuzz(func(t *testing.T, sec int64, counter uint64) {
		id, err := NewMessageID(time.Unix(sec, 0), counter)
		ok := sec >= 0 && sec <= 9999999999 && counter <= 9999999999999999
		if (err == nil) != ok {
			t.Fatalf(
				"NewMessageID(%d, %d): ошибка %v, а части %s",
				sec,
				counter,
				err,
				map[bool]string{true: "в диапазоне", false: "вне диапазона"}[ok],
			)
		}
		if err != nil {
			return
		}
		if id.Created().Unix() != sec || id.Counter() != counter {
			t.Fatalf("части %d/%d вернулись как %d/%d", sec, counter, id.Created().Unix(), id.Counter())
		}
		if !fuzzMidRe.MatchString(id.String()) {
			t.Fatalf("mid печатается вне грамматики: %s", id)
		}
	})
}

// legacyEscapeOracle задаёт замены ADR-0062 независимо от кодировщика.
var legacyEscapeOracle = strings.NewReplacer(
	"#!NGINXNM", `\`+"u0023!NGINXNM",
	"\xe2\x80\xa8", `\`+"u2028",
	"\xe2\x80\xa9", `\`+"u2029",
	"\n", " ",
	"\r", " ",
)

func FuzzLegacyRoundTrip(f *testing.F) {
	f.Add(`{"n":1}`, int64(1785874935), uint64(3), int64(1785874990123))
	f.Add(`x}`+LegacyEnd+`y`, int64(1), uint64(1), int64(0))
	f.Add(``, int64(0), uint64(0), int64(5))
	f.Add("a\r\n"+LegacyBegin+"\xe2\x80\xa9#", int64(9), uint64(9), int64(9))

	f.Fuzz(func(t *testing.T, body string, sec int64, counter uint64, nowMs int64) {
		id, err := NewMessageID(time.Unix(sec, 0), counter)
		if err != nil {
			return
		}
		now := time.UnixMilli(nowMs)
		enc := LegacyEncoder{Now: func() time.Time { return now }}
		s := enc.Encode(LegacyMessage{ID: id, Body: body})
		if !strings.HasPrefix(s, LegacyBegin) || !strings.HasSuffix(s, LegacyEnd) {
			t.Fatalf("кадр не ограничен маркерами: %q", s)
		}

		frames, err := DecodeLegacy(s)
		if err != nil {
			t.Fatalf("кадр собственного кодировщика не разобрался: %v (тело %q)", err, body)
		}
		if len(frames) != 1 {
			t.Fatalf("кадров %d из одного сообщения с телом %q", len(frames), body)
		}
		if frames[0].MID != id || frames[0].ID != counter {
			t.Fatalf("mid и id не пережили круг: %v, %d", frames[0].MID, frames[0].ID)
		}
		if want := legacyEscapeOracle.Replace(body); frames[0].Text != want {
			t.Fatalf("тело %q вернулось как %q, а ждали %q", body, frames[0].Text, want)
		}
	})
}

func FuzzLegacyFrameSurvivesClientSplit(f *testing.F) {
	for _, tt := range legacySplitCases {
		f.Add(tt.body)
	}
	id, err := ParseMessageID(labMID)
	if err != nil {
		f.Fatalf("mid эталона обязан разбираться: %v", err)
	}
	enc := LegacyEncoder{Now: fixedClock(labDelivery)}

	f.Fuzz(func(t *testing.T, body string) {
		m := LegacyMessage{ID: id, Body: body}
		frame := enc.EncodeBytes(m)
		if size, _ := legacySize(m); len(frame) != size || cap(frame) != size {
			t.Fatalf("кадр в %d байт с ёмкостью %d, а legacySize — %d: тело %q", len(frame), cap(frame), size, body)
		}

		pieces := clientSplit(string(frame))
		if len(pieces) != 1 {
			t.Fatalf("регулярка клиента нашла кусков %d вместо одного: кадр %q", len(pieces), frame)
		}
		if !json.Valid([]byte(body)) {
			return
		}
		got, err := clientText(pieces[0])
		if err != nil {
			t.Fatalf("кусок не разобрался JSON.parse клиента: %v, кадр %q", err, frame)
		}
		want, err := decodeJSON(body)
		if err != nil {
			t.Fatalf("тело прошло json.Valid, но не разобралось: %v, тело %q", err, body)
		}
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("text у клиента %#v, а тело — %#v: кадр %q", got, want, frame)
		}
	})
}

func FuzzDecodeLegacy(f *testing.F) {
	f.Add(
		`#!NGINXNMS!#{"id":3,"mid":"17858749350000000000000003","channel":"-","tag":"039","time":"Tue, 04 Aug 2026 20:23:10 GMT","text":{"n":1}}#!NGINXNME!#`,
	)
	f.Add("")

	f.Fuzz(func(_ *testing.T, s string) {
		_, _ = DecodeLegacy(s)
	})
}

func FuzzDecodeFrame(f *testing.F) {
	f.Add([]byte{0x0a, 0x00})

	f.Fuzz(func(t *testing.T, b []byte) {
		var rb pb.RequestBatch
		if err := DecodeFrame(b, &rb); err != nil {
			return
		}
		out, err := EncodeFrame(&rb)
		if err != nil {
			t.Fatalf("разобранный кадр не перекодируется: %v", err)
		}
		var again pb.RequestBatch
		if err := DecodeFrame(out, &again); err != nil {
			t.Fatalf("перекодированный кадр не разбирается: %v", err)
		}
	})
}
