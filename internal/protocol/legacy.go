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

// legacyTagDigits — длина поля tag: последние цифры unix-времени в
// миллисекундах на момент отдачи. Поле декоративное и ничего не
// идентифицирует (site/content/docs/compatibility/formats.md §6.1).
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

// LegacyEncoder собирает легаси-текстовый поток: его получает клиент без
// binaryMode=true (FR-22).
//
// Тело на валидность JSON кодировщик не проверяет: его один раз на сообщение
// проверяет публикация (ValidLegacyBody).
type LegacyEncoder struct {
	// Now — источник момента отдачи. Оригинал читает часы внутри цикла, на
	// каждое сообщение отдельно, поэтому здесь функция, а не одно значение.
	// Пустое значение означает time.Now.
	Now func() time.Time
}

// Encode собирает поток из сообщений; без сообщений результат пустой, без
// обрамления. Тело подставляется значением, а не JSON-строкой (ADR-0017), с
// заменами ADR-0062 (legacy_escape.go).
func (e LegacyEncoder) Encode(msgs ...LegacyMessage) string { return string(e.EncodeBytes(msgs...)) }

// EncodeBytes — тот же поток срезом байт, собранный одним выделением памяти
// точного размера. Волна переподключений после перезапуска кодирует потоки
// докачки всех клиентов одновременно, и рост среза удвоением с копиями
// string ↔ []byte утроил бы её память (замеры make bench/linux).
func (e LegacyEncoder) EncodeBytes(msgs ...LegacyMessage) []byte {
	size, growth := 0, 0
	for _, m := range msgs {
		n, g := legacySize(m)
		size += n
		growth += g
	}
	out := make([]byte, 0, size)
	for _, m := range msgs {
		// Когда заменами не удлиняется ни одно тело потока (почти всегда),
		// маркеры и разделители строк второй раз не ищутся.
		out = e.appendFrame(out, m, growth > 0 && hasEscapes(m.Body))
	}
	return out
}

// Части шаблона кадра (site/content/docs/compatibility/formats.md §6.1) в порядке записи; по ним же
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
// вошедший. Для момента отдачи раньше 1970-01-01 00:00:00.100 tag короче
// legacyTagDigits, и размер — верхняя граница.
func legacySize(m LegacyMessage) (size, growth int) {
	var digits [20]byte
	growth = legacyGrowth(m.Body)
	return len(LegacyBegin) + len(legacyID) + len(strconv.AppendUint(digits[:0], m.ID.Counter(), 10)) +
		len(legacyMID) + 2*midBytes + len(legacyChannel) + legacyTagDigits + len(legacyTime) + legacyTimeLen +
		len(legacyText) + len(m.Body) + growth + len(legacyClose) + len(LegacyEnd), growth
}

// appendFrame дописывает к dst кадр одного сообщения, не выделяя памяти сверх
// роста самого dst. Тело — с заменами ADR-0062; escapes — hasEscapes(m.Body):
// есть ли в теле маркер или разделитель строк.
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
// вокруг допустимы, как у JSON.parse). Зовётся при публикации, один раз на
// сообщение; на байты кадра не влияет. Иное тело недоверенному источнику
// отвергается: оно дописывало бы кадру свои поля (ADR-0057). Доверенному оно
// стоит предупреждения в журнале (FR-23): браузерный клиент такое тело молча
// пропускает (site/content/docs/compatibility/formats.md §6.3).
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
// Разбор строг к обрамлению: мусор между кадрами означает повреждённый поток.
// В кадре собственного кодировщика маркеров внутри тела нет. LegacyEnd внутри
// тела чужого кадра (у оригинала тело не экранируется) ломает разбор так же,
// как на браузерном клиенте (site/content/docs/compatibility/formats.md §6.3).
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
