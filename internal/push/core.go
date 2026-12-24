package push

import (
	"context"
	"log/slog"
	"math"
	"sync"
	"time"

	"bsetup-push/internal/config"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/logrepeat"
	"bsetup-push/internal/tenant"
)

// Trust задаётся маршрутом, а не адресом или способом аутентификации (FR-08).
type Trust int

const (
	Untrusted Trust = iota
	Trusted
)

func (t Trust) String() string {
	if t == Trusted {
		return "доверенный"
	}
	return "недоверенный"
}

type Options struct {
	Store    Store
	Bus      Bus
	Presence Presence
	Hub      *hub.Hub
	Origin   string
	Limits   config.Limits
	Metrics  Metrics
	Logger   *slog.Logger

	Now func() time.Time

	// Нулевой StoreTimeout или BusTimeout не ограничивает операцию со стороны ядра.
	StoreTimeout time.Duration
	BusTimeout   time.Duration

	QueueMessages int
	QueueBytes    int

	BusQueueMessages int
	BusQueueBytes    int

	BusRetryDelay    time.Duration
	BusRetryMaxDelay time.Duration
}

type Core struct {
	store    Store
	bus      Bus
	presence Presence
	hub      *hub.Hub
	origin   string
	limits   config.Limits
	metrics  Metrics
	log      *slog.Logger
	now      func() time.Time

	repeats *logrepeat.Repeats

	peers peerKnowledge

	limiter *limiter

	linesMu       sync.Mutex
	lines         map[string]*line
	queueMessages int
	queueBytes    int
	storeTimeout  time.Duration
	busTimeout    time.Duration

	// couriers защищён linesMu.
	couriers         map[string]*courier
	busQueueMessages int
	busQueueBytes    int
	busRetryDelay    time.Duration
	busRetryMaxDelay time.Duration

	halt   context.Context //nolint:containedctx // жизнь отправителей ядра до срока остановки, а не запроса
	giveUp context.CancelFunc
}

func New(o Options) *Core {
	halt, giveUp := context.WithCancel(context.Background())
	c := &Core{
		store:    o.Store,
		bus:      o.Bus,
		presence: o.Presence,
		hub:      o.Hub,
		origin:   o.Origin,
		limits:   o.Limits,
		metrics:  o.Metrics,
		log:      o.Logger,
		now:      o.Now,
		repeats:  logrepeat.New(logrepeat.DefaultWindow, nil),
		limiter:  newLimiter(o.Now),

		lines:         map[string]*line{},
		queueMessages: o.QueueMessages,
		queueBytes:    o.QueueBytes,
		storeTimeout:  o.StoreTimeout,
		busTimeout:    o.BusTimeout,

		couriers:         map[string]*courier{},
		busQueueMessages: o.BusQueueMessages,
		busQueueBytes:    o.BusQueueBytes,
		busRetryDelay:    o.BusRetryDelay,
		busRetryMaxDelay: o.BusRetryMaxDelay,
		halt:             halt,
		giveUp:           giveUp,
	}
	if c.busQueueMessages <= 0 {
		c.busQueueMessages = defaultBusQueueMessages
	}
	if c.busQueueBytes <= 0 {
		c.busQueueBytes = defaultBusQueueBytes
	}
	if c.busRetryDelay <= 0 {
		c.busRetryDelay = defaultBusRetryDelay
	}
	if c.busRetryMaxDelay < c.busRetryDelay {
		c.busRetryMaxDelay = max(defaultBusRetryMaxDelay, c.busRetryDelay)
	}
	if c.queueMessages <= 0 {
		c.queueMessages = defaultQueueMessages
	}
	if c.queueBytes <= 0 {
		c.queueBytes = defaultQueueBytes
	}
	if c.metrics == nil {
		c.metrics = nopMetrics{}
	}
	if c.log == nil {
		c.log = slog.Default()
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.hub == nil {
		c.hub = hub.New(hub.Options{Logger: c.log})
	}
	return c
}

func (c *Core) Hub() *hub.Hub { return c.hub }

// Нулевые rate_limit_* означают наследование; прочие подмены нужны ядру без валидатора.
func (c *Core) limitsOf(t *tenant.Tenant) config.Limits {
	l := t.Limits
	if l.MaxPayload <= 0 {
		l.MaxPayload = c.limits.MaxPayload
	}
	if l.MaxMessagesPerRequest <= 0 {
		l.MaxMessagesPerRequest = c.limits.MaxMessagesPerRequest
	}
	if l.MaxChannelsPerRequest <= 0 {
		l.MaxChannelsPerRequest = c.limits.MaxChannelsPerRequest
	}
	if l.MaxConnPerChannel <= 0 {
		l.MaxConnPerChannel = c.limits.MaxConnPerChannel
	}
	if l.MessageTTL <= 0 {
		l.MessageTTL = c.limits.MessageTTL
	}
	if l.RateLimitPubRPS <= 0 {
		l.RateLimitPubRPS = c.limits.RateLimitPubRPS
	}
	if l.RateLimitPubBurst <= 0 {
		l.RateLimitPubBurst = c.limits.RateLimitPubBurst
	}
	if l.RateLimitSubRPS <= 0 {
		l.RateLimitSubRPS = c.limits.RateLimitSubRPS
	}
	if l.RateLimitSubBurst <= 0 {
		l.RateLimitSubBurst = c.limits.RateLimitSubBurst
	}
	// false не отличим от отсутствия: арендатор не может выключить общий rate limit.
	if !l.RateLimitEnabled {
		l.RateLimitEnabled = c.limits.RateLimitEnabled
	}
	return l
}

func (c *Core) MaxPayload(t *tenant.Tenant) int {
	if t == nil {
		return c.limits.MaxPayload
	}
	return c.limitsOf(t).MaxPayload
}

func ttlSeconds(d time.Duration) uint32 {
	seconds := int64(d / time.Second)
	switch {
	case seconds <= 0:
		return 0
	case seconds > math.MaxUint32:
		return math.MaxUint32
	default:
		return uint32(seconds)
	}
}
