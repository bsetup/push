package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"bsetup-push/internal/push"
)

// Реестр процессов (FR-40): запись этого процесса и выдача живых с вычисткой
// мёртвых. Читают его восстановление шины (ADR-0044) и inspect -processes.
// Метки присутствия каналов — в presence.go.

// PublishStats публикует запись этого процесса, проставляя ей время по часам
// драйвера: по нему же запись потом признают мёртвой, и брать его из двух
// разных источников нельзя.
func (p *Presence) PublishStats(ctx context.Context, s push.ProcessStats) error {
	ctx, cancel := p.pool.op(ctx)
	defer cancel()

	s.At = p.now()
	raw, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("кодирование записи процесса %q: %w", s.UID, err)
	}

	index := processIndexKey(p.prefix)
	pipe := p.client.Pipeline()
	pipe.Set(ctx, p.processKey(s.UID), raw, p.ttl)
	pipe.SAdd(ctx, index, s.UID)
	// Срок индекса продлевается вместе с записью: иначе кластер, остановленный
	// целиком, оставил бы в хранилище множество uid'ов навсегда.
	pipe.Expire(ctx, index, p.ttl)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("публикация записи процесса %q: %w", s.UID, err)
	}
	return nil
}

// Processes отдаёт живые записи, вычищая мёртвые прямо на чтении (FR-40).
// Присутствие на чтение (inspect, ADR-0041) мёртвых не вычищает: мёртвыми их
// признают его собственные часы, и inspect с убежавшими часами стёр бы записи
// живых процессов.
//
// Список uid'ов ведётся отдельным множеством: SCAN по образцу обходил бы всё
// пространство ключей сервера Redis, общего с хранилищем (ADR-0025).
func (p *Presence) Processes(ctx context.Context) ([]push.ProcessStats, error) {
	ctx, cancel := p.pool.op(ctx)
	defer cancel()

	index := processIndexKey(p.prefix)
	uids, err := p.client.SMembers(ctx, index).Result()
	if err != nil {
		return nil, fmt.Errorf("чтение индекса процессов: %w", err)
	}
	if len(uids) == 0 {
		return nil, nil
	}

	keys := make([]string, len(uids))
	for i, uid := range uids {
		keys[i] = p.processKey(uid)
	}
	values, err := p.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("чтение записей процессов: %w", err)
	}

	now := p.now()
	out := make([]push.ProcessStats, 0, len(uids))
	var dead []string
	for i, v := range values {
		s, ok := decodeProcess(v)
		if !ok || !s.At.Add(p.ttl).After(now) {
			dead = append(dead, uids[i])
			continue
		}
		out = append(out, s)
	}
	if !p.readOnly {
		p.forget(ctx, index, dead)
	}

	// Порядок — по uid: порядок выдачи порт не задаёт, а устойчивый ответ
	// читать и сравнивать проще, чем случайный.
	slices.SortFunc(out, func(a, b push.ProcessStats) int { return strings.Compare(a.UID, b.UID) })
	return out, nil
}

// RemoveStats снимает запись процесса uid из индекса и хранилища одним
// конвейером: штатно остановленный процесс уходит из выдачи сразу.
// Записи нет — не отказ: SREM и DEL отсутствующего ничего не меняют.
func (p *Presence) RemoveStats(ctx context.Context, uid string) error {
	ctx, cancel := p.pool.op(ctx)
	defer cancel()

	pipe := p.client.Pipeline()
	pipe.SRem(ctx, processIndexKey(p.prefix), uid)
	pipe.Del(ctx, p.processKey(uid))
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("снятие записи процесса %q: %w", uid, err)
	}
	return nil
}

// forget убирает мёртвые записи из индекса и хранилища. Отказ уборки не
// отменяет ответ: выдача уже собрана, а неубранная запись протухнет по TTL.
func (p *Presence) forget(ctx context.Context, index string, dead []string) {
	if len(dead) == 0 {
		return
	}

	keys := make([]string, len(dead))
	for i, uid := range dead {
		keys[i] = p.processKey(uid)
	}
	pipe := p.client.Pipeline()
	pipe.SRem(ctx, index, dead)
	pipe.Del(ctx, keys...)
	if _, err := pipe.Exec(ctx); err != nil {
		p.log.Error("мёртвые записи процессов не вычищены",
			slog.Int("processes", len(dead)), slog.Any("error", err))
		return
	}
	p.log.Info("записи мёртвых процессов вычищены", slog.Any("uids", dead))
}

// decodeProcess разбирает запись процесса. Отсутствие ключа и битая запись —
// одно и то же для вызывающего: такой процесс считается мёртвым.
func decodeProcess(v any) (push.ProcessStats, bool) {
	raw, ok := v.(string)
	if !ok {
		return push.ProcessStats{}, false
	}
	var s push.ProcessStats
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return push.ProcessStats{}, false
	}
	return s, true
}

// processKey — запись одного процесса. Записи и индекс — в слоте {proc}
// (keys.go): Processes читает записи одним MGET по uid'ам индекса.
func (p *Presence) processKey(uid string) string { return p.prefix + ":{proc}:uid:" + uid }

// processIndexKey — множество uid'ов процессов, публиковавших записи.
func processIndexKey(prefix string) string { return prefix + ":{proc}" }
