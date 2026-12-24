package memory

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/push"
)

const (
	defaultOnlineTTL   = 120 * time.Second
	defaultOnlineDelta = 10 * time.Second
)

type PresenceOptions struct {
	OnlineTTL   time.Duration
	OnlineDelta time.Duration
	Now         func() time.Time
	Logger      *slog.Logger
}

type Presence struct {
	now func() time.Time
	ttl time.Duration
	log *slog.Logger

	mu    sync.Mutex
	marks map[markKey]time.Time

	sweepAt time.Time
	procs   map[string]push.ProcessStats
}

type markKey struct {
	tenant string
	public bool
	id     channel.ID
}

func NewPresence(o PresenceOptions) *Presence {
	p := &Presence{
		now:   o.Now,
		ttl:   o.OnlineTTL + o.OnlineDelta,
		log:   o.Logger,
		marks: map[markKey]time.Time{},
		procs: map[string]push.ProcessStats{},
	}
	if p.now == nil {
		p.now = time.Now
	}
	if o.OnlineTTL <= 0 {
		p.ttl = defaultOnlineTTL + o.OnlineDelta
	}
	if o.OnlineDelta <= 0 {
		p.ttl += defaultOnlineDelta
	}
	if p.log == nil {
		p.log = slog.Default()
	}
	return p
}

func (p *Presence) Close() error { return nil }

func (p *Presence) Ping(context.Context) error { return nil }

func (p *Presence) Touch(ctx context.Context, tenant string, rcpt []channel.Ref) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	p.sweepLocked(now)
	until := now.Add(p.ttl)
	for _, ref := range rcpt {
		for _, k := range markKeys(tenant, ref) {
			p.marks[k] = until
		}
	}
	return nil
}

// sweepLocked ограничивает рост карты истёкших меток.
// Вызывается только под mu.
func (p *Presence) sweepLocked(now time.Time) {
	if now.Before(p.sweepAt) {
		return
	}
	for k, until := range p.marks {
		if !until.After(now) {
			delete(p.marks, k)
		}
	}
	p.sweepAt = now.Add(p.ttl)
}

func (p *Presence) Online(ctx context.Context, tenant string, rcpt []channel.Ref) ([]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	out := make([]bool, 0, len(rcpt))
	for _, ref := range rcpt {
		alive := false
		for _, k := range markKeys(tenant, ref) {
			if until, ok := p.marks[k]; ok && until.After(now) {
				alive = true
			}
		}
		out = append(out, alive)
	}
	return out, nil
}

func (p *Presence) PublishStats(ctx context.Context, s push.ProcessStats) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	s.At = p.now()
	p.procs[s.UID] = s
	return nil
}

func (p *Presence) Processes(ctx context.Context) ([]push.ProcessStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	live, dead := p.liveProcesses()
	// Журналирование вне mu не задерживает Touch и Online.
	for _, s := range dead {
		p.log.Info("запись мёртвого процесса вычищена", slog.String("uid", s.UID), slog.Time("at", s.At))
	}
	slices.SortFunc(live, func(a, b push.ProcessStats) int { return strings.Compare(a.UID, b.UID) })
	return live, nil
}

func (p *Presence) liveProcesses() (live, dead []push.ProcessStats) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	live = make([]push.ProcessStats, 0, len(p.procs))
	for uid, s := range p.procs {
		if s.At.Add(p.ttl).After(now) {
			live = append(live, s)
			continue
		}
		delete(p.procs, uid)
		dead = append(dead, s)
	}
	return live, dead
}

func (p *Presence) RemoveStats(ctx context.Context, uid string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.procs, uid)
	return nil
}

func markKeys(tenant string, ref channel.Ref) []markKey {
	keys := make([]markKey, 0, 2)
	if !ref.Private.IsZero() {
		keys = append(keys, markKey{tenant: tenant, id: ref.Private})
	}
	if ref.HasPublic {
		keys = append(keys, markKey{tenant: tenant, public: true, id: ref.Public})
	}
	return keys
}
