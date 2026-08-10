package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/push"
)

const (
	// Умолчания срока жизни метки (FR-33). Нулевое значение в опциях означает
	// «не задано»: метка со сроком в ноль секунд протухала бы в тот же миг, и
	// такая опечатка в конфиге стоила бы всего присутствия.
	defaultOnlineTTL   = 120 * time.Second
	defaultOnlineDelta = 10 * time.Second
)

// markKind — какая часть канала помечена: приватная или публичная. Это два
// ключа одной метки: клиент спрашивает присутствие тем идентификатором,
// который знает, и оба обязаны отвечать одинаково.
type markKind string

const (
	privateMark markKind = "p"
	publicMark  markKind = "s"
)

// PresenceOptions — параметры драйвера присутствия. Собираются в DI-корне
// (internal/app).
type PresenceOptions struct {
	DSN       string
	KeyPrefix string

	OnlineTTL   time.Duration
	OnlineDelta time.Duration

	// Now — часы драйвера. Вынесены полем по той же причине, что и у Store:
	// протухание метки иначе проверялось бы двухминутным ожиданием.
	Now func() time.Time

	Logger *slog.Logger
}

// Presence — метки присутствия и реестр процессов в Redis: общее состояние
// кластера, а не одного процесса (docs/architecture.md §3).
//
// Жива ли метка, решают часы драйвера по записанному сроку, а не срок ключа:
// TTL Redis здесь уборщик — он убирает метки процесса, ушедшего без снятия, и
// без него они копились бы в общем хранилище вечно. Правило «online_ttl +
// online_delta» при этом одно на все драйверы порта, включая те, у которых
// собственного TTL нет вовсе (sqldb).
type Presence struct {
	client *goredis.Client
	prefix string
	// ttl — итоговый срок жизни метки, online_ttl + online_delta.
	ttl time.Duration
	now func() time.Time
	log *slog.Logger
}

func NewPresence(o PresenceOptions) (*Presence, error) {
	client, err := newClient(o.DSN)
	if err != nil {
		return nil, err
	}

	p := &Presence{
		client: client,
		prefix: prefixOr(o.KeyPrefix),
		ttl:    o.OnlineTTL + o.OnlineDelta,
		now:    o.Now,
		log:    o.Logger,
	}
	if o.OnlineTTL <= 0 {
		p.ttl = defaultOnlineTTL + o.OnlineDelta
	}
	if o.OnlineDelta <= 0 {
		p.ttl += defaultOnlineDelta
	}
	if p.now == nil {
		p.now = time.Now
	}
	if p.log == nil {
		p.log = slog.Default()
	}
	return p, nil
}

// Close существует ради единообразия драйверов: лайфсайкл процесса закрывает
// порт, не зная, есть ли за ним соединение.
func (p *Presence) Close() error { return p.client.Close() }

// Ping отвечает на вопрос /readyz о доступности порта.
func (p *Presence) Ping(ctx context.Context) error { return p.client.Ping(ctx).Err() }

// Touch помечает обе части каждого канала подписки (ADR-0009, FR-39). Ключи
// ставятся одним конвейером: у соединения каналов бывает несколько, и круг
// запросов на каждый ключ отдельно стоил бы стольких же RTT.
func (p *Presence) Touch(ctx context.Context, tenant string, rcpt []channel.Ref) error {
	if len(rcpt) == 0 {
		return nil
	}

	until := strconv.FormatInt(p.now().Add(p.ttl).UnixNano(), 10)
	pipe := p.client.Pipeline()
	for _, ref := range rcpt {
		for _, key := range p.markKeys(tenant, ref) {
			pipe.Set(ctx, key, until, p.ttl)
		}
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("отметка присутствия арендатора %q: %w", tenant, err)
	}
	return nil
}

// Online отвечает по каждому каналу в порядке запроса. Канал с обеими частями
// считается онлайн, если жива хоть одна из них: части — не разные каналы, а
// два имени одного.
func (p *Presence) Online(ctx context.Context, tenant string, rcpt []channel.Ref) ([]bool, error) {
	out := make([]bool, len(rcpt))
	keys := make([]string, 0, 2*len(rcpt))
	// bounds[i] — конец диапазона ключей получателя i: ответ обязан идти
	// позиция в позицию с запросом, а ключей у получателя один или два.
	bounds := make([]int, len(rcpt))
	for i, ref := range rcpt {
		keys = append(keys, p.markKeys(tenant, ref)...)
		bounds[i] = len(keys)
	}
	if len(keys) == 0 {
		return out, nil
	}

	values, err := p.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("чтение присутствия арендатора %q: %w", tenant, err)
	}
	if len(values) != len(keys) {
		return nil, fmt.Errorf("чтение присутствия арендатора %q: ответ на %d ключей из %d", tenant, len(values), len(keys))
	}

	now := p.now()
	from := 0
	for i, to := range bounds {
		for _, v := range values[from:to] {
			if p.markAlive(v, now) {
				out[i] = true
				break
			}
		}
		from = to
	}
	return out, nil
}

// PublishStats публикует запись этого процесса, проставляя ей время по часам
// драйвера: по нему же запись потом признают мёртвой, и брать его из двух
// разных источников нельзя.
func (p *Presence) PublishStats(ctx context.Context, s push.ProcessStats) error {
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
// Список uid'ов ведётся отдельным множеством, а не ищется по образцу: SCAN по
// общему с хранилищем инстансу обходил бы всё пространство ключей.
func (p *Presence) Processes(ctx context.Context) ([]push.ProcessStats, error) {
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
	p.forget(ctx, index, dead)

	// Порядок — по uid: у выдачи /server-stat/ порядок контрактом не задан, а
	// устойчивый ответ читать и сравнивать проще, чем случайный.
	slices.SortFunc(out, func(a, b push.ProcessStats) int { return strings.Compare(a.UID, b.UID) })
	return out, nil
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

// markAlive отвечает, жива ли метка. Значение — срок в наносекундах: чужая
// запись в наше пространство имён не должна выглядеть как присутствие.
func (p *Presence) markAlive(v any, now time.Time) bool {
	raw, ok := v.(string)
	if !ok {
		// Ключа нет — метки нет; это единственный штатный случай отсутствия.
		return false
	}
	nanos, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		p.log.Error("метка присутствия не разобрана", slog.String("value", raw), slog.Any("error", err))
		return false
	}
	return time.Unix(0, nanos).After(now)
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

// markKeys — ключи метки одного канала: приватный, публичный или оба.
func (p *Presence) markKeys(tenant string, ref channel.Ref) []string {
	keys := make([]string, 0, 2)
	if !ref.Private.IsZero() {
		keys = append(keys, markKey(p.prefix, tenant, privateMark, ref.Private))
	}
	if ref.HasPublic {
		keys = append(keys, markKey(p.prefix, tenant, publicMark, ref.Public))
	}
	return keys
}

// markKey — ключ метки. Арендатор стоит последним: всё перед ним фиксированной
// длины, и никакой его идентификатор не может склеиться с соседним ключом в
// один и тот же — то есть арендаторы не видят меток друг друга (FR-43).
func markKey(prefix, tenant string, kind markKind, id channel.ID) string {
	return prefix + ":online:" + string(kind) + ":" + id.String() + ":" + tenant
}

// processKey — запись одного процесса.
func (p *Presence) processKey(uid string) string { return p.prefix + ":proc:" + uid }

// processIndexKey — множество uid'ов процессов, публиковавших записи.
func processIndexKey(prefix string) string { return prefix + ":procs" }
