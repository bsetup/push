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
	defaultOnlineTTL   = 120 * time.Second
	defaultOnlineDelta = 10 * time.Second
)

type markKind string

const (
	privateMark markKind = "p"
	publicMark  markKind = "s"
)

type PresenceOptions struct {
	DSN       string
	KeyPrefix string

	OnlineTTL   time.Duration
	OnlineDelta time.Duration

	OpTimeout    time.Duration
	MaxOpenConns int

	Now func() time.Time

	ReadOnly bool

	Logger *slog.Logger
}

// Presence использует часы драйвера и TTL Redis по ADR-0025.
type Presence struct {
	client goredis.UniversalClient
	pool   pool
	prefix string

	ttl time.Duration
	now func() time.Time

	readOnly bool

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

func (p *Presence) Close() error { return p.client.Close() }

func (p *Presence) Ping(ctx context.Context) error {
	ctx, cancel := p.pool.op(ctx)
	defer cancel()
	return p.client.Ping(ctx).Err()
}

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

func (p *Presence) Online(ctx context.Context, tenant string, rcpt []channel.Ref) ([]bool, error) {
	ctx, cancel := p.pool.op(ctx)
	defer cancel()

	out := make([]bool, len(rcpt))
	keys := make([]string, 0, 2*len(rcpt))
	// bounds разделяет ключи получателей, у которых по одному или два ключа.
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

func (p *Presence) markAlive(v any, now time.Time) bool {
	raw, ok := v.(string)
	if !ok {
		return false
	}
	nanos, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		p.log.Error("метка присутствия не разобрана", slog.String("value", raw), slog.Any("error", err))
		return false
	}
	return time.Unix(0, nanos).After(now)
}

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

func markKey(prefix, tenant string, kind markKind, id channel.ID) string {
	return tenantSlot(prefix, tenant) + "online:" + string(kind) + ":" + id.String()
}
