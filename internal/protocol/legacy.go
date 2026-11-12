package protocol

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Маркеры легаси-текстового формата, унаследованные от
// nginx-push-stream-module. Границей между сообщениями служат они сами:
// разделителя между кадрами нет (FR-22).
const (
	LegacyBegin = "#!NGINXNMS!#"
	LegacyEnd   = "#!NGINXNME!#"
)

// legacyTagDigits — длина поля tag: три последние цифры unix-времени в
// миллисекундах на момент отдачи. Поле декоративное, идентификатором не
// является (docs/compatibility.md §6.1).
const legacyTagDigits = 3

// LegacyMessage — сообщение на входе кодировщика. Остальные поля шаблона
// вычисляются из момента отдачи и самого идентификатора.
type LegacyMessage struct {
	ID   MessageID
	Body string
}

// LegacyFrame — разобранный кадр легаси-потока: все шесть полей шаблона §6.1 в
// том виде, в каком они пришли на провод.
type LegacyFrame struct {
	ID      uint64
	MID     MessageID
	Channel string
	Tag     string
	Time    string
	Text    string
}

// LegacyEncoder собирает легаси-текстовый поток — то, что уходит клиенту, пока
// binaryMode не равен "true" (FR-22).
//
// Тело на валидность JSON кодировщик не проверяет: проверка делается один раз
// при публикации, а не на каждого подписчика каждого сообщения (П7-02), — там
// недоверенному источнику тело не JSON отвергается (ADR-0057), а доверенному
// стоит записи в журнал (FR-23, ADR-0017).
type LegacyEncoder struct {
	// Now — источник момента отдачи. Оригинал читает часы внутри цикла, на
	// каждое сообщение отдельно, поэтому здесь функция, а не одно значение.
	// Пустое значение означает time.Now.
	Now func() time.Time
}

// Encode собирает поток из сообщений. Сообщений нет — результат пустой, без
// обрамления. Тело подставляется значением, а не JSON-строкой
// ([ADR-0017](../../docs/adr/0017-legacy-text-raw-body.md)), и меняется в трёх
// местах, которые резали бы кадр на клиенте: решётка маркера и U+2028/U+2029
// пишутся своими JSON-escape, LF и CR — пробелом; значение одного JSON-значения
// от этого не меняется ([ADR-0062](../../docs/adr/0062-legacy-frame-escapes-client-splitters.md)).
func (e LegacyEncoder) Encode(msgs ...LegacyMessage) string { return string(e.EncodeBytes(msgs...)) }

// EncodeBytes — тот же поток срезом байт, собранный одним выделением памяти
// точного размера. Докачка по курсору — до сотни сообщений на каждого
// переподключившегося клиента, и волна переподключений после перезапуска
// кодирует их одновременно: рост среза удвоением и копии string ↔ []byte
// утраивали её память (Linux-замеры шага 27).
func (e LegacyEncoder) EncodeBytes(msgs ...LegacyMessage) []byte {
	size, growth := 0, 0
	for _, m := range msgs {
		n, g := legacySize(m)
		size += n
		growth += g
	}
	out := make([]byte, 0, size)
	for _, m := range msgs {
		if growth == 0 {
			// Ни одно тело потока не удлиняется заменами — так почти всегда, —
			// и маркеры с разделителями строк второй раз не ищутся.
			out = e.appendFrame(out, m, false)
			continue
		}
		out = e.Append(out, m)
	}
	return out
}

// Части шаблона кадра (docs/compatibility.md §6.1) в порядке записи; по ним же
// legacySize считает размер кадра.
const (
	legacyID      = `{"id":`
	legacyMID     = `,"mid":"`
	legacyChannel = `","channel":"-","tag":"`
	legacyTime    = `","time":"`
	legacyText    = `","text":`
	legacyClose   = `}`
	// legacyTimeLen — длина поля time: http.TimeFormat пишется фиксированной
	// ширины, день — всегда двумя цифрами.
	legacyTimeLen = len(http.TimeFormat)
)

// legacySize — размер кадра сообщения и рост тела от замен, в размер уже
// вошедший: шаблон, десятичная запись счётчика, 26 цифр mid, три цифры tag,
// время и тело с заменами. Для момента отдачи раньше 1970-01-01 00:00:00.100
// tag короче трёх цифр, и размер — верхняя граница.
func legacySize(m LegacyMessage) (size, growth int) {
	var digits [20]byte
	growth = legacyGrowth(m.Body)
	return len(LegacyBegin) + len(legacyID) + len(strconv.AppendUint(digits[:0], m.ID.Counter(), 10)) +
		len(legacyMID) + 2*midBytes + len(legacyChannel) + legacyTagDigits + len(legacyTime) + legacyTimeLen +
		len(legacyText) + len(m.Body) + growth + len(legacyClose) + len(LegacyEnd), growth
}

// Append дописывает к dst кадр одного сообщения, не выделяя памяти сверх роста
// самого dst. Тело — с заменами ADR-0062, как у Encode.
func (e LegacyEncoder) Append(dst []byte, m LegacyMessage) []byte {
	return e.appendFrame(dst, m, hasEscapes(m.Body))
}

// appendFrame — Append, которому уже известно, есть ли в теле маркер или
// разделитель строк (escapes).
func (e LegacyEncoder) appendFrame(dst []byte, m LegacyMessage, escapes bool) []byte {
	at := e.now()
	dst = append(dst, LegacyBegin...)
	dst = append(dst, legacyID...)
	dst = strconv.AppendUint(dst, m.ID.Counter(), 10)
	dst = append(dst, legacyMID...)
	dst = hex.AppendEncode(dst, m.ID[:])
	dst = append(dst, legacyChannel...)
	dst = appendLegacyTag(dst, at)
	dst = append(dst, legacyTime...)
	dst = at.UTC().AppendFormat(dst, http.TimeFormat)
	dst = append(dst, legacyText...)
	dst = appendLegacyBody(dst, m.Body, escapes)
	dst = append(dst, legacyClose...)
	return append(dst, LegacyEnd...)
}

// ValidLegacyBody сообщает, одно ли тело JSON-значение (RFC 8259, пробелы
// вокруг допустимы, как у JSON.parse). На байты кадра проверка не влияет —
// тело подставляется в любом случае, с одними и теми же заменами (ADR-0062),
// а значение у клиента они сохраняют одному JSON-значению. Её следствие — у
// источника: недоверенному иное тело отвергается, иначе оно дописывало бы
// кадру свои поля (ADR-0057), доверенному стоит предупреждения в журнале
// (FR-23, ADR-0017), а браузерный клиент тело, не ставшее JSON, молча
// пропускает (docs/compatibility.md §6.3). Зовётся при публикации, один раз на
// сообщение (П7-02).
func ValidLegacyBody(body []byte) bool { return json.Valid(body) }

func (e LegacyEncoder) now() time.Time {
	if e.Now == nil {
		return time.Now()
	}
	return e.Now()
}

// appendLegacyTag воспроизводит Date.now().toString().substring(length-3)
// оригинала.
func appendLegacyTag(dst []byte, at time.Time) []byte {
	var buf [20]byte
	ms := strconv.AppendInt(buf[:0], at.UnixMilli(), 10)
	if len(ms) > legacyTagDigits {
		ms = ms[len(ms)-legacyTagDigits:]
	}
	return append(dst, ms...)
}

// DecodeLegacy разбирает легаси-поток на кадры. Разбор идёт по шаблону, а не
// как JSON: поле text подставлено значением и валидным JSON быть не обязано, а
// граница кадра определяется маркерами. Text — тело так, как оно стоит в кадре,
// с заменами кодировщика (ADR-0062), а не исходное. Пустой поток — ноль кадров
// без ошибки: это законный ответ на запрос без сообщений.
//
// Разбор строг к обрамлению — мусор между кадрами означает повреждённый поток.
// В кадре собственного кодировщика маркеров внутри тела нет. Подстрока
// LegacyEnd внутри тела чужого кадра — например, оригинала, который тело не
// экранирует, — ломает разбор так же, как ломает его на браузерном клиенте
// (docs/compatibility.md §6.3).
func DecodeLegacy(stream string) ([]LegacyFrame, error) {
	var frames []LegacyFrame
	for rest := stream; rest != ""; {
		payload, ok := strings.CutPrefix(rest, LegacyBegin)
		if !ok {
			return nil, fmt.Errorf("легаси-поток: кадр %d не начинается маркером %s", len(frames)+1, LegacyBegin)
		}
		payload, rest, ok = strings.Cut(payload, LegacyEnd)
		if !ok {
			return nil, fmt.Errorf("легаси-поток: кадр %d не закрыт маркером %s", len(frames)+1, LegacyEnd)
		}
		frame, err := decodeLegacyFrame(payload)
		if err != nil {
			return nil, fmt.Errorf("легаси-поток: кадр %d: %w", len(frames)+1, err)
		}
		frames = append(frames, frame)
	}
	return frames, nil
}

func decodeLegacyFrame(payload string) (LegacyFrame, error) {
	p := legacyParser{rest: payload}
	p.literal(`{"id":`)
	idText := p.until(`,"mid":"`)
	midText := p.until(`","channel":"`)

	var frame LegacyFrame
	frame.Channel = p.until(`","tag":"`)
	frame.Tag = p.until(`","time":"`)
	frame.Time = p.until(`","text":`)
	if p.err != nil {
		return LegacyFrame{}, p.err
	}

	text, ok := strings.CutSuffix(p.rest, `}`)
	if !ok {
		return LegacyFrame{}, errors.New("кадр не закрыт символом }")
	}
	frame.Text = text

	id, err := strconv.ParseUint(idText, 10, 64)
	if err != nil {
		return LegacyFrame{}, fmt.Errorf("поле id не является десятичным числом: %w", err)
	}
	frame.ID = id

	mid, err := ParseMessageID(midText)
	if err != nil {
		return LegacyFrame{}, fmt.Errorf("поле mid: %w", err)
	}
	frame.MID = mid

	return frame, nil
}

// legacyParser идёт по шаблону слева направо, накапливая первую ошибку: так
// разбор шести полей читается как сам шаблон, без проверки err после каждого
// шага.
type legacyParser struct {
	rest string
	err  error
}

func (p *legacyParser) literal(lit string) {
	if p.err != nil {
		return
	}
	rest, ok := strings.CutPrefix(p.rest, lit)
	if !ok {
		p.err = fmt.Errorf("ожидался литерал %s", lit)
		return
	}
	p.rest = rest
}

func (p *legacyParser) until(sep string) string {
	if p.err != nil {
		return ""
	}
	value, rest, ok := strings.Cut(p.rest, sep)
	if !ok {
		p.err = fmt.Errorf("не найден разделитель %s", sep)
		return ""
	}
	p.rest = rest
	return value
}
