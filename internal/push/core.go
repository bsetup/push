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

// Trust — доверенность источника запроса. Свойство маршрута, а не сети и не
// адреса: /pub/ доверенный, /rest/ и любой кадр WebSocket — нет (FR-08). Сам
// /pub/ защищает способ арендатора (FR-59) — сеть (NFR-21) или пароль Basic
// (FR-60) обычного режима, подпись публикации облачного (FR-61), — и проверяет
// его транспорт до ядра: модель доверия о нём не знает.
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

// Options — зависимости ядра. Собираются в DI-корне (internal/app), а не по
// конструкторам доменных пакетов (docs/development/style.md §4).
type Options struct {
	Store    Store
	Bus      Bus
	Presence Presence
	Hub      *hub.Hub
	Origin   string
	Limits   config.Limits
	Metrics  Metrics
	Logger   *slog.Logger

	// Now — часы ограничителя частоты и учёта номеров шины (sequence.go).
	// Вынесены полем по той же причине, что и у драйверов: восполнение
	// корзины иначе проверялось бы ожиданием реальной секунды на каждое
	// утверждение. nil — time.Now.
	Now func() time.Time

	// StoreTimeout и BusTimeout — сроки операций конвейера публикаций и
	// отправителя в шину: store.op_timeout и bus.op_timeout. Ставит их ядро
	// поверх сроков драйвера (см. commit, ADR-0039). Ноль — без срока со
	// стороны ядра.
	StoreTimeout time.Duration
	BusTimeout   time.Duration

	// QueueMessages и QueueBytes — предел очереди арендатора; ноль —
	// умолчание. Вынесены в опции ради тестов: проверять умолчания
	// defaultQueueMessages и defaultQueueBytes означало бы заполнять очередь
	// ради одного утверждения.
	QueueMessages int
	QueueBytes    int

	// BusQueueMessages и BusQueueBytes — предел очереди отправителя в шину
	// арендатора; ноль — умолчание. Вынесены в опции ради тестов, как и
	// предел очереди конвейера.
	BusQueueMessages int
	BusQueueBytes    int

	// BusRetryDelay и BusRetryMaxDelay — первая пауза повтора отказавшей
	// пачки отправителем в шину и её потолок (courier_retry.go); ноль —
	// умолчание. Вынесены в опции ради тестов: повтор с паузой в секунды
	// проверялся бы ожиданием реальных секунд.
	BusRetryDelay    time.Duration
	BusRetryMaxDelay time.Duration
}

// Core — ядро: публикация, подписка, модель доверия и лимиты. Транспорта не
// знает (NFR-12), драйверов — тоже: только порты Store, Bus, Presence и
// локальный реестр соединений (NFR-08).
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

	// repeats прореживает записи об отказах, которые при долгой аварии
	// приходят на каждую публикацию: хранилище, шина, присутствие
	// (logrepeat).
	repeats *logrepeat.Repeats

	// peers — знание о других инстансах по реестру процессов: решает, снимать
	// ли соединения после разрыва подписки на шину (peers.go, ADR-0044).
	peers peerKnowledge

	// limiter — ограничитель частоты запросов (FR-36). Живёт в ядре, а не в
	// транспорте: пороги берутся из эффективных лимитов арендатора
	// (limitsOf), и решение по ним — правило ядра (NFR-12).
	limiter *limiter

	// lines — конвейеры публикаций по арендаторам (line.go, ADR-0039).
	linesMu       sync.Mutex
	lines         map[string]*line
	queueMessages int
	queueBytes    int
	storeTimeout  time.Duration
	busTimeout    time.Duration

	// couriers — отправители в шину по арендаторам (courier.go); под той же
	// linesMu, что и конвейеры.
	couriers         map[string]*courier
	busQueueMessages int
	busQueueBytes    int
	busRetryDelay    time.Duration
	busRetryMaxDelay time.Duration

	// halt — жизнь повторов отправителей в шину; giveUp отменяет его, когда
	// срок остановки вышел (Drain). Отменённый, он прерывает и паузу повтора,
	// и идущую попытку (courier_retry.go). Отмена необратима, повторная —
	// безвредна.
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

// Hub — локальный реестр соединений процесса. Наружу он нужен писателю
// WebSocket: порог сброса считается от предела буфера (BufferBytes); сами
// соединения транспорт получает через Subscribe, а не отсюда.
func (c *Core) Hub() *hub.Hub { return c.hub }

// limitsOf — эффективные лимиты арендатора (FR-44). Правило наследования одно
// и живёт в config (inheritTenantLimits): у арендатора из файла и из таблицы
// арендаторов ключи [limits] приходят уже итоговыми, а нулей там, где ноль
// бессмыслен, валидатор не пропускает. Подмена нуля общим
// значением действует здесь только у порогов rate_limit_*: ноль
// порога в конфигурации законен и значит «не задан» (FR-36). У остальных
// ключей она — страховка ядра, собранного без config (тесты, встраивание):
// лимит в ноль сообщений отверг бы любую публикацию.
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
	// Выключатель наследуется по тому же правилу «нулевое значение — не
	// задано», и у булева нуля оно означает одностороннее переопределение:
	// арендатор может включить ограничитель себе при общем выключенном, но не
	// может выключить себе при общем включённом. Отличить «не задано» от
	// «задано false» в TOML нечем, а трёхзначный ключ ради этого не заводится:
	// снять ограничение с отдельного арендатора можно его же порогом.
	if !l.RateLimitEnabled {
		l.RateLimitEnabled = c.limits.RateLimitEnabled
	}
	return l
}

// MaxPayload — предел размера тела запроса арендатора (FR-20). Правило
// наследования лимита принадлежит ядру, поэтому транспорт спрашивает предел
// здесь, а не складывает его из конфигурации сам (NFR-12, FR-44).
func (c *Core) MaxPayload(t *tenant.Tenant) int {
	if t == nil {
		return c.limits.MaxPayload
	}
	return c.limitsOf(t).MaxPayload
}

// ttlSeconds переводит горизонт конфигурации в единицы поля expiry.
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
