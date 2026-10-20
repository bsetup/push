package protocol

import (
	"encoding/json"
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
// Тело на валидность JSON кодировщик не проверяет: проверка — единственное
// следствие которой запись в журнал (FR-23, ADR-0017) — делается один раз при
// публикации, а не на каждого подписчика каждого сообщения (П7-02).
type LegacyEncoder struct {
	// Now — источник момента отдачи. Оригинал читает часы внутри цикла, на
	// каждое сообщение отдельно, поэтому здесь функция, а не одно значение.
	// Пустое значение означает time.Now.
	Now func() time.Time
}

// Encode собирает поток из сообщений. Сообщений нет — результат пустой, без
// обрамления. Тело подставляется побайтово, без экранирования: единственная
// операция над ним — копирование в шаблон
// ([ADR-0017](../../docs/adr/0017-legacy-text-raw-body.md)).
func (e LegacyEncoder) Encode(msgs ...LegacyMessage) string {
	var out []byte
	for _, m := range msgs {
		out = e.Append(out, m)
	}
	return string(out)
}

// Append дописывает к dst кадр одного сообщения.
func (e LegacyEncoder) Append(dst []byte, m LegacyMessage) []byte {
	at := e.now()
	dst = append(dst, LegacyBegin...)
	dst = append(dst, `{"id":`...)
	dst = strconv.AppendUint(dst, m.ID.Counter(), 10)
	dst = append(dst, `,"mid":"`...)
	dst = append(dst, m.ID.String()...)
	dst = append(dst, `","channel":"-","tag":"`...)
	dst = append(dst, legacyTag(at)...)
	dst = append(dst, `","time":"`...)
	dst = at.UTC().AppendFormat(dst, http.TimeFormat)
	dst = append(dst, `","text":`...)
	dst = append(dst, m.Body...)
	dst = append(dst, `}`...)
	return append(dst, LegacyEnd...)
}

// ValidLegacyBody сообщает, разбирается ли тело как JSON. Единственное
// следствие проверки — предупреждение в журнале (FR-23, ADR-0017): на байты
// кадра она не влияет, тело подставляется сырым в любом случае, — а браузерный
// клиент тело, не ставшее JSON, молча пропускает (docs/compatibility.md §6.3).
// Зовётся при публикации, один раз на сообщение (П7-02).
func ValidLegacyBody(body string) bool { return json.Valid([]byte(body)) }

func (e LegacyEncoder) now() time.Time {
	if e.Now == nil {
		return time.Now()
	}
	return e.Now()
}

// legacyTag воспроизводит Date.now().toString().substring(length-3) оригинала.
func legacyTag(at time.Time) string {
	ms := strconv.FormatInt(at.UnixMilli(), 10)
	if len(ms) <= legacyTagDigits {
		return ms
	}
	return ms[len(ms)-legacyTagDigits:]
}

// DecodeLegacy разбирает легаси-поток на кадры. Разбор идёт по шаблону, а не
// как JSON: поле text подставлено сырым и валидным JSON быть не обязано, а
// граница кадра определяется маркерами. Пустой поток — ноль кадров без ошибки:
// это законный ответ на запрос без сообщений.
//
// Разбор строг к обрамлению — мусор между кадрами означает повреждённый поток.
// Подстрока LegacyEnd внутри тела ломает разбор так же, как ломает его на
// браузерном клиенте: оригинал этого случая не защищает, и защита здесь была
// бы отклонением от побайтовой совместимости (docs/compatibility.md §6.3).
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
		return LegacyFrame{}, fmt.Errorf("кадр не закрыт символом }")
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
