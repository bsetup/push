package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/push"
)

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
	// TTL индекса убирает uid после полной остановки кластера.
	pipe.Expire(ctx, index, p.ttl)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("публикация записи процесса %q: %w", s.UID, err)
	}
	return nil
}

// Processes не удаляет записи в режиме inspect: его часы могут
// опережать часы живых процессов.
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
	var dead, observed []string
	for i, v := range values {
		s, ok := decodeProcess(v)
		if !ok || !s.At.Add(p.ttl).After(now) {
			// Отсутствующий ключ передаётся как пустая строка; пустое
			// сохранённое значение — тоже мёртвая запись.
			raw, _ := v.(string)
			dead = append(dead, uids[i])
			observed = append(observed, raw)
			continue
		}
		out = append(out, s)
	}
	if !p.readOnly {
		if p.processPause != nil && len(dead) > 0 {
			p.processPause(dead)
		}
		p.forget(ctx, index, dead, observed)
	}

	slices.SortFunc(out, func(a, b push.ProcessStats) int { return strings.Compare(a.UID, b.UID) })
	return out, nil
}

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

// forgetScript атомарно сверяет значение: иначе уборка потеряла бы
// запись, обновлённую после выборки.
// Lua записан одной строкой для построчного RESP-парсера теста
// (presence_resp_test.go).
var forgetScript = goredis.NewScript("local n = #KEYS - 1 local removed = 0 " +
	"for i = 1, n do local cur = redis.call('GET', KEYS[i+1]) " +
	"if not cur then redis.call('SREM', KEYS[1], ARGV[i]) removed = removed + 1 " +
	"elseif cur == ARGV[n+i] then redis.call('DEL', KEYS[i+1]) " +
	"redis.call('SREM', KEYS[1], ARGV[i]) removed = removed + 1 " +
	"end end return removed")

// forget не отменяет ответ при ошибке: оставшиеся записи
// протухнут по TTL.
func (p *Presence) forget(ctx context.Context, index string, dead, observed []string) {
	if len(dead) == 0 {
		return
	}

	keys := make([]string, 0, len(dead)+1)
	keys = append(keys, index)
	args := make([]any, 0, 2*len(dead))
	for _, uid := range dead {
		keys = append(keys, p.processKey(uid))
		args = append(args, uid)
	}
	for _, v := range observed {
		args = append(args, v)
	}
	if _, err := forgetScript.Run(ctx, p.client, keys, args...).Int(); err != nil {
		p.log.Error("мёртвые записи процессов не вычищены",
			slog.Int("processes", len(dead)), slog.Any("error", err))
		return
	}
	p.log.Info("записи мёртвых процессов вычищены", slog.Any("uids", dead))
}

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

func (p *Presence) processKey(uid string) string { return p.prefix + ":{proc}:uid:" + uid }

func processIndexKey(prefix string) string { return prefix + ":{proc}" }
