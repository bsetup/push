package redis

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/channel"
)

const (
	// defaultOnlineTTL и defaultOnlineDelta — умолчания срока жизни метки
	// (FR-33). Ноль в опциях означает «не задано», как у Store и в
	// memory/presence.go: метка со сроком в ноль секунд протухала бы в тот же
	// миг.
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

	// OpTimeout и MaxOpenConns — presence.op_timeout и
	// presence.max_open_conns. Ноль — умолчание.
	OpTimeout    time.Duration
	MaxOpenConns int

	// Now — часы драйвера. Тест подменяет их, иначе протухание метки
	// проверялось бы ожиданием её срока (online_ttl + online_delta).
	Now func() time.Time

	// ReadOnly — присутствие только на чтение (inspect, ADR-0041).
	ReadOnly bool

	Logger *slog.Logger
}

// Presence — метки присутствия и реестр процессов в Redis: общее состояние
// кластера, а не одного процесса (site/content/docs/architecture/state.md §3).
//
// Жива ли метка, решают часы драйвера по записанному сроку, а не срок ключа
// (ADR-0025). TTL Redis здесь уборщик: он убирает метки процесса, ушедшего без
// снятия, и без него они копились бы в общем хранилище вечно. Правило
// «online_ttl + online_delta» одно на все драйверы порта, в том числе на sqldb,
// где TTL ключа нет.
type Presence struct {
	client goredis.UniversalClient
	pool   pool
	prefix string
	// ttl — итоговый срок жизни метки, online_ttl + online_delta.
	ttl time.Duration
	now func() time.Time
	// readOnly — присутствие inspect: записи процессов не вычищаются.
	readOnly bool
	// processPause — пауза теста между классификацией и уборкой мёртвых
	// записей: в ней тест перепубликовывает запись и проверяет, что уборка
	// свежую не уносит. В работе поле пустое.
	processPause func(dead []string)
	log          *slog.Logger
}

func NewPresence(o PresenceOptions) (*Presence, error) {
	pl := newPool(o.OpTimeout, o.MaxOpenConns)
	client, err := newClient(o.DSN, pl, nil)
	if err != nil {
		return nil, err
	}

	p := &Presence{
		client:   client,
		pool:     pl,
		prefix:   prefixOr(o.KeyPrefix),
		ttl:      o.OnlineTTL + o.OnlineDelta,
		now:      o.Now,
		readOnly: o.ReadOnly,
		log:      o.Logger,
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
func (p *Presence) Ping(ctx context.Context) error {
	ctx, cancel := p.pool.op(ctx)
	defer cancel()
	return p.client.Ping(ctx).Err()
}

// Touch помечает обе части каждого канала подписки (ADR-0009, FR-39). Ключи
// ставятся одним конвейером: у соединения каналов бывает несколько, и круг
// запросов на каждый ключ отдельно стоил бы стольких же RTT.
func (p *Presence) Touch(ctx context.Context, tenant string, rcpt []channel.Ref) error {
	ctx, cancel := p.pool.op(ctx)
	defer cancel()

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
	ctx, cancel := p.pool.op(ctx)
	defer cancel()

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

// markKey — ключ метки, в слоте арендатора (keys.go): метки соединения
// ставятся одним конвейером, а читаются одним MGET. Тег арендатора не
// склеивается с соседним, и арендаторы не видят меток друг друга (FR-43).
func markKey(prefix, tenant string, kind markKind, id channel.ID) string {
	return tenantSlot(prefix, tenant) + "online:" + string(kind) + ":" + id.String()
}
