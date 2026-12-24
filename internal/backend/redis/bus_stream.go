package redis

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/push"
)

const (
	fieldEnvelope = "envelope"
	fieldAnchor   = "anchor"
)

// Одного ID мало: заново созданный поток может выдать тот же ID.
type position struct {
	id  string
	sum uint64
}

func positionOf(m goredis.XMessage) position {
	return position{id: m.ID, sum: digest(m.Values)}
}

func digest(values map[string]any) uint64 {
	const (
		offset = 14695981039346656037
		prime  = 1099511628211
	)
	sum := uint64(offset)
	add := func(s string) {
		for i := range len(s) {
			sum ^= uint64(s[i])
			sum *= prime
		}
		sum *= prime // разделитель — нулевой байт: xor с нулём ничего не меняет
	}
	for _, k := range slices.Sorted(maps.Keys(values)) {
		add(k)
		v, ok := values[k].(string)
		if !ok {
			v = fmt.Sprint(values[k])
		}
		add(v)
	}
	return sum
}

// Без XDEL наличие позиции доказывает непрерывность хвоста (ADR-0080).
func continues(pos position, page []goredis.XMessage) ([]goredis.XMessage, bool) {
	if len(page) == 0 || page[0].ID != pos.id || digest(page[0].Values) != pos.sum {
		return nil, false
	}
	return page[1:], true
}

func entryOf(m goredis.XMessage) (env push.Envelope, size int, anchor bool, err error) {
	if raw, ok := m.Values[fieldEnvelope].(string); ok {
		env, err = decodeEnvelope([]byte(raw))
		return env, len(raw), false, err
	}
	if _, ok := m.Values[fieldAnchor]; ok {
		return push.Envelope{}, 0, true, nil
	}
	return push.Envelope{}, 0, false, errors.New("в записи потока нет ни конверта, ни якоря")
}

type replayLimit struct {
	envelopes int
	bytes     int
}

type backlog struct {
	origin string
	limit  replayLimit
	envs   []push.Envelope
	bytes  int
}

func (bl *backlog) add(env push.Envelope, size int) bool {
	if env.Origin == bl.origin {
		return true
	}
	bl.envs = append(bl.envs, env)
	bl.bytes += size
	return len(bl.envs) <= bl.limit.envelopes && bl.bytes <= bl.limit.bytes
}

type pageVerdict int

const (
	pageMore pageVerdict = iota
	pageEnd
	pageLost
	pageOver
)

func (bl *backlog) take(pos position, page []goredis.XMessage) (position, pageVerdict, []error) {
	after, ok := continues(pos, page)
	if !ok {
		return pos, pageLost, nil
	}
	var bad []error
	for _, m := range after {
		env, size, anchor, err := entryOf(m)
		switch {
		case err != nil:
			bad = append(bad, fmt.Errorf("запись %s: %w", m.ID, err))
		case anchor:
		case !bl.add(env, size):
			return pos, pageOver, bad
		}
	}
	if len(after) > 0 {
		pos = positionOf(after[len(after)-1])
	}
	if len(after) < readCount {
		return pos, pageEnd, bad
	}
	return pos, pageMore, bad
}

// Часы Redis защищают общую историю от опережающих часов процесса.
func trimBelow(last int64, retention time.Duration) string {
	threshold := last - retention.Milliseconds()
	if last <= 0 || threshold <= 0 {
		return ""
	}
	return strconv.FormatInt(threshold, 10)
}

func idMillis(id string) (int64, bool) {
	ms, _, ok := strings.Cut(id, "-")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(ms, 10, 64)
	return n, err == nil
}
