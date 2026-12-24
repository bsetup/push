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

const (
	LegacyBegin = "#!NGINXNMS!#"
	LegacyEnd   = "#!NGINXNME!#"
)

const legacyTagDigits = 3

type LegacyMessage struct {
	ID   MessageID
	Body string
}

type LegacyFrame struct {
	ID      uint64
	MID     MessageID
	Channel string
	Tag     string
	Time    string
	Text    string
}

type LegacyEncoder struct {
	// Now вызывается для каждого сообщения, как часы оригинала; nil означает time.Now.
	Now func() time.Time
}

func (e LegacyEncoder) Encode(msgs ...LegacyMessage) string { return string(e.EncodeBytes(msgs...)) }

// Точный размер ограничивает память при одновременной докачке после перезапуска.
func (e LegacyEncoder) EncodeBytes(msgs ...LegacyMessage) []byte {
	size, growth := 0, 0
	for _, m := range msgs {
		n, g := legacySize(m)
		size += n
		growth += g
	}
	out := make([]byte, 0, size)
	for _, m := range msgs {
		out = e.appendFrame(out, m, growth > 0 && hasEscapes(m.Body))
	}
	return out
}

const (
	legacyID      = `{"id":`
	legacyMID     = `,"mid":"`
	legacyChannel = `","channel":"-","tag":"`
	legacyTime    = `","time":"`
	legacyText    = `","text":`
	legacyClose   = `}`

	legacyTimeLen = len(http.TimeFormat)
)

// До 1970-01-01 00:00:00.100 tag короче, поэтому размер — верхняя граница.
func legacySize(m LegacyMessage) (size, growth int) {
	var digits [20]byte
	growth = legacyGrowth(m.Body)
	return len(LegacyBegin) + len(legacyID) + len(strconv.AppendUint(digits[:0], m.ID.Counter(), 10)) +
		len(legacyMID) + 2*midBytes + len(legacyChannel) + legacyTagDigits + len(legacyTime) + legacyTimeLen +
		len(legacyText) + len(m.Body) + growth + len(legacyClose) + len(LegacyEnd), growth
}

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

func ValidLegacyBody(body []byte) bool { return json.Valid(body) }

func (e LegacyEncoder) now() time.Time {
	if e.Now == nil {
		return time.Now()
	}
	return e.Now()
}

// appendLegacyTag воспроизводит Date.now().toString().substring(length-3) оригинала.
func appendLegacyTag(dst []byte, at time.Time) []byte {
	var buf [20]byte
	ms := strconv.AppendInt(buf[:0], at.UnixMilli(), 10)
	if len(ms) > legacyTagDigits {
		ms = ms[len(ms)-legacyTagDigits:]
	}
	return append(dst, ms...)
}

// DecodeLegacy возвращает Text с заменами кодировщика, не обязательно валидный JSON (ADR-0062).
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
