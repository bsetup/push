package protocol

import (
	"encoding/json"
	"fmt"
	"log/slog"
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
type LegacyEncoder struct {
	// Now — источник момента отдачи. Оригинал читает часы внутри цикла, на
	// каждое сообщение отдельно, поэтому здесь функция, а не одно значение.
	// Пустое значение означает time.Now.
	Now func() time.Time
	// Log принимает предупреждение о теле, не разбираемом как JSON (FR-23).
	// Пустое значение означает slog.Default().
	Log *slog.Logger
}

// Encode собирает поток из сообщений. Сообщений нет — результат пустой, без
// обрамления. Тело подставляется побайтово, без экранирования: единственная
// операция над ним — копирование в шаблон
// ([ADR-0017](../../docs/adr/0017-legacy-text-raw-body.md)).
func (e LegacyEncoder) Encode(msgs ...LegacyMessage) string {
	var out strings.Builder
	for _, m := range msgs {
		at := e.now()
		e.warnIfNotJSON(m)

		out.WriteString(LegacyBegin)
		out.WriteString(`{"id":`)
		out.WriteString(strconv.FormatUint(m.ID.Counter(), 10))
		out.WriteString(`,"mid":"`)
		out.WriteString(m.ID.String())
		out.WriteString(`","channel":"-","tag":"`)
		out.WriteString(legacyTag(at))
		out.WriteString(`","time":"`)
		out.WriteString(at.UTC().Format(http.TimeFormat))
		out.WriteString(`","text":`)
		out.WriteString(m.Body)
		out.WriteString(`}`)
		out.WriteString(LegacyEnd)
	}
	return out.String()
}

// warnIfNotJSON — единственное следствие проверки тела на валидность JSON: на
// байты ответа она не влияет, сообщение доставляется в любом случае (ADR-0017,
// FR-23). Само тело в лог не попадает: оно принадлежит порталу.
func (e LegacyEncoder) warnIfNotJSON(m LegacyMessage) {
	if json.Valid([]byte(m.Body)) {
		return
	}
	e.log().Warn("тело сообщения не разбирается как JSON, доставляется как есть",
		slog.String("mid", m.ID.String()),
		slog.Int("body_bytes", len(m.Body)))
}

func (e LegacyEncoder) now() time.Time {
	if e.Now == nil {
		return time.Now()
	}
	return e.Now()
}

func (e LegacyEncoder) log() *slog.Logger {
	if e.Log == nil {
		return slog.Default()
	}
	return e.Log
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
