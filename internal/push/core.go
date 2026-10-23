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
// адреса: /pub/ и /server-stat/ доверенные, /rest/ и любой кадр WebSocket —
// нет (FR-08). Сам /pub/ защищён исключительно сетевой изоляцией (NFR-21).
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

// ServerStatsFunc — источник JSON для команды serverStats и маршрута
// /server-stat/. Ядро его не собирает: счётчики процесса живут в
// internal/stats (шаг 12), а здесь остаётся только шов, чтобы команда
// отвечала тем же телом, что и HTTP-маршрут (docs/compatibility.md §9.2).
type ServerStatsFunc func(ctx context.Context) (string, error)

// Counters — суточные счётчики процесса глазами ядра: считать публикуемые
// сообщения по полю IncomingMessage.type умеет только оно. Интерфейс объявлен
// здесь, у потребителя (NFR-08); ведёт счётчики internal/stats, а свести тип
// вне шаблона к «unknown» — правило самого счётчика, а не ядра.
type Counters interface {
	Message(kind string)
}

// nopCounters — счётчики процесса, которых нет. Ядро собирают и без них:
// в тестах доменных правил статистика лишняя, а разыменование nil на горячем
// пути публикации стоило бы дороже пустого вызова.
type nopCounters struct{}

func (nopCounters) Message(string) {}

// Options — зависимости ядра. Собираются в DI-корне (internal/app), а не по
// конструкторам доменных пакетов (docs/development.md §4).
type Options struct {
	Store       Store
	Bus         Bus
	Presence    Presence
	Hub         *hub.Hub
	Origin      string
	Limits      config.Limits
	ServerStats ServerStatsFunc
	Counters    Counters
	Metrics     Metrics
	Logger      *slog.Logger

	// Now — часы ограничителя частоты. Вынесены полем по той же причине, что и
	// у драйверов: восполнение корзины иначе проверялось бы ожиданием реальной
	// секунды на каждое утверждение.
	Now func() time.Time

	// StoreTimeout и BusTimeout — сроки операций конвейера публикаций:
	// store.op_timeout и bus.op_timeout. Драйверы ограничивают операции и сами,
	// но конвейер один на арендатора, и зависшая операция остановила бы все
	// его публикации — поэтому срок ставит и ядро, не полагаясь на чужую
	// реализацию (ADR-0039). Ноль — без срока со стороны ядра.
	StoreTimeout time.Duration
	BusTimeout   time.Duration

	// QueueMessages и QueueBytes — предел очереди арендатора; ноль —
	// умолчание. Вынесены в опции ради тестов, как буфер писателя у
	// hub.Options: проверять предел в 64 МиБ означало бы гонять их ради одного
	// утверждения.
	QueueMessages int
	QueueBytes    int

	// BusQueueMessages и BusQueueBytes — предел очереди отправителя в шину
	// арендатора; ноль — умолчание. Вынесены в опции ради тестов, как и
	// предел очереди конвейера.
	BusQueueMessages int
	BusQueueBytes    int
}

// Core — ядро: публикация, подписка, модель доверия и лимиты. Транспорта не
// знает вовсе (NFR-12), драйверов — тоже: только порты Store, Bus, Presence и
// локальный реестр соединений (NFR-08).
type Core struct {
	store       Store
	bus         Bus
	presence    Presence
	hub         *hub.Hub
	origin      string
	limits      config.Limits
	serverStats ServerStatsFunc
	counters    Counters
	metrics     Metrics
	log         *slog.Logger

	// repeats прореживает записи об отказах, которые при долгой аварии
	// приходят на каждую публикацию: хранилище, шина, присутствие
	// (logrepeat, П6-12). Метрики считают каждое событие.
	repeats *logrepeat.Repeats

	// peers — знание о других инстансах по реестру процессов: решает, снимать
	// ли соединения после разрыва подписки на шину (peers.go, ADR-0044).
	peers peerKnowledge

	// limiter — ограничитель частоты запросов (FR-36). Живёт в ядре, а не в
	// транспорте: пороги поарендные, а арендатора знает ядро (NFR-12).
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
}

func New(o Options) *Core {
	c := &Core{
		store:       o.Store,
		bus:         o.Bus,
		presence:    o.Presence,
		hub:         o.Hub,
		origin:      o.Origin,
		limits:      o.Limits,
		serverStats: o.ServerStats,
		counters:    o.Counters,
		metrics:     o.Metrics,
		log:         o.Logger,
		repeats:     logrepeat.New(logrepeat.DefaultWindow, nil),
		limiter:     newLimiter(o.Now),

		lines:         map[string]*line{},
		queueMessages: o.QueueMessages,
		queueBytes:    o.QueueBytes,
		storeTimeout:  o.StoreTimeout,
		busTimeout:    o.BusTimeout,

		couriers:         map[string]*courier{},
		busQueueMessages: o.BusQueueMessages,
		busQueueBytes:    o.BusQueueBytes,
	}
	if c.busQueueMessages <= 0 {
		c.busQueueMessages = defaultBusQueueMessages
	}
	if c.busQueueBytes <= 0 {
		c.busQueueBytes = defaultBusQueueBytes
	}
	if c.queueMessages <= 0 {
		c.queueMessages = defaultQueueMessages
	}
	if c.queueBytes <= 0 {
		c.queueBytes = defaultQueueBytes
	}
	if c.counters == nil {
		c.counters = nopCounters{}
	}
	if c.metrics == nil {
		c.metrics = nopMetrics{}
	}
	if c.log == nil {
		c.log = slog.Default()
	}
	if c.hub == nil {
		c.hub = hub.New(hub.Options{Logger: c.log})
	}
	return c
}

// Hub — локальный реестр соединений процесса. Нужен наружу двоим: статистике
// (число каналов процесса, шаг 12) и остановке (рассылка SERVER_RESTART,
// шаг 13); транспорт получает соединения через Subscribe, а не отсюда.
func (c *Core) Hub() *hub.Hub { return c.hub }

// limitsOf — эффективные лимиты арендатора (FR-44). Правило наследования одно
// и живёт в config (inheritTenantLimits): у арендатора из файла, из таблицы
// арендаторов и у неявного default ключи [limits] приходят уже итоговыми, а
// нулей там, где ноль бессмыслен, валидатор не пропускает. Подмена нуля общим
// значением действует здесь по существу только у порогов rate_limit_*: ноль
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
