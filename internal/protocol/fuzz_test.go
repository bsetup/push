package protocol

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"bsetup-push/internal/protocol/pb"
)

// Фазз-цели аудита П11 (docs/plans/02-audit.md). Обычный go test прогоняет их
// на затравках; поиском фаззер занимается make fuzz (шаг 24). Оракулы —
// грамматика ^[0-9]{26}$ и порядок строк, а не сам разбор.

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

// Разбор mid принимает ровно грамматику ^[0-9]{26}$, переживает круги
// «строка → mid → строка» и «mid → 13 байт → mid», согласован с
// NewMessageID по частям и сохраняет порядок строк (FR-27).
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

// 13 байт с провода принимаются тогда и только тогда, когда каждый полубайт —
// десятичная цифра, и печатаются в строку, которая разбирается обратно в тот
// же mid.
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

// Сборка mid из частей принимает ровно диапазоны 10 и 16 цифр и раскладывается
// обратно на те же части (ADR-0002).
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

// Кадр легаси-формата ограничен маркерами и разбирается обратно в то же
// сообщение, если маркеров нет в самом теле: маркер в теле — известное
// наследство оригинала (аудит П11-14), не дефект кодека.
func FuzzLegacyRoundTrip(f *testing.F) {
	f.Add(`{"n":1}`, int64(1785874935), uint64(3), int64(1785874990123))
	f.Add(`x}`+LegacyEnd+`y`, int64(1), uint64(1), int64(0))
	f.Add(``, int64(0), uint64(0), int64(5))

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
		hasMarker := strings.Contains(body, LegacyEnd) || strings.Contains(body, LegacyBegin)
		if err != nil {
			if !hasMarker {
				t.Fatalf("кадр без маркеров в теле не разобрался: %v (тело %q)", err, body)
			}
			return
		}
		if len(frames) != 1 {
			if !hasMarker {
				t.Fatalf("кадров %d из тела без маркеров %q", len(frames), body)
			}
			return
		}
		if frames[0].MID != id || frames[0].ID != counter {
			t.Fatalf("mid и id не пережили круг: %v, %d", frames[0].MID, frames[0].ID)
		}
		if frames[0].Text != body && !hasMarker {
			t.Fatalf("тело %q вернулось как %q", body, frames[0].Text)
		}
	})
}

// Разбор легаси-формата не паникует ни на каком вводе.
func FuzzDecodeLegacy(f *testing.F) {
	f.Add(
		`#!NGINXNMS!#{"id":3,"mid":"17858749350000000000000003","channel":"-","tag":"039","time":"Tue, 04 Aug 2026 20:23:10 GMT","text":{"n":1}}#!NGINXNME!#`,
	)
	f.Add("")

	f.Fuzz(func(_ *testing.T, s string) {
		_, _ = DecodeLegacy(s)
	})
}

// Принятый кадр protobuf перекодируется и разбирается снова: разбор не
// принимает того, что сам не смог бы выдать.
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
