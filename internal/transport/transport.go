// Package transport — HTTP-слой bsetup-pushd: роутер по [[listener]], разбор
// запроса, вызов ядра, отображение ошибок и сериализация ответа. Бизнес-правил
// здесь нет ни одного — они целиком в internal/push (NFR-12).
package transport

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"bsetup-push/internal/config"
	"bsetup-push/internal/logrepeat"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// defaultPollTimeout — сколько long-polling ждёт первое сообщение. Значение
// принадлежит внешнему контракту (FR-13, site/content/docs/compatibility/routes.md §1.5) и ключа
// конфигурации не имеет: клиент модуля pull рассчитывает на него.
const defaultPollTimeout = 40 * time.Second

// defaultPingInterval — период ping на WebSocket-соединении, как у оригинала
// (FR-16, site/content/docs/compatibility/websocket.md §8.1, websocket.js:19); своего ключа
// конфигурации у периода нет. Отсутствие pong к следующему ping рвёт
// соединение, поэтому период задаёт и срок обнаружения мёртвого клиента.
// Более короткий limits.online_ttl сокращает период до себя: метку присутствия
// продлевает pong на ping, и реже online_ttl метка живого клиента истекала бы
// между продлениями (ADR-0079).
const defaultPingInterval = 120 * time.Second

// defaultWSWriteTimeout — предел одной записи в WebSocket-соединение; ключа
// конфигурации у него нет. Клиент, набивший окно TCP, иначе держал бы
// писателя, буфер и сессию бесконечно, а переполнение буфера этот случай не
// ловит: очередь пуста, потому что сообщение уже забрал писатель.
const defaultWSWriteTimeout = 10 * time.Second

// defaultCloseGrace — сколько закрытие WebSocket ждёт ответного кадра
// клиента. Ключа конфигурации у срока нет: исправный клиент отвечает за одно
// время доставки, а молчащего ждать незачем — он и так узнает о закрытии по
// обрыву.
const defaultCloseGrace = time.Second

// defaultReadBodyTimeout — срок чтения тела, когда он не задан: умолчание
// server.read_body_timeout.
const defaultReadBodyTimeout = 30 * time.Second

// lastIDGrace — срок чтения последнего идентификатора канала, когда контекст
// запроса уже отменён (остановка процесса). Срок короткий: ответ и так
// отдаётся вдогонку, и растягивать остановку ради заголовка незачем.
const lastIDGrace = time.Second

// Options — зависимости транспорта. Собираются в DI-корне (internal/app), а не
// по конструкторам (docs/development/style.md §4).
type Options struct {
	Core    *push.Core
	Tenants tenant.KeyResolver
	Paths   config.Paths

	// TrustedProxies — сети обратных прокси в нотации CIDR: только их заголовку
	// X-Forwarded-For можно верить при определении адреса клиента (NFR-20).
	TrustedProxies []string

	// Counters — счётчики процесса: живые соединения по транспортам.
	Counters Counters

	// Metrics — эксплуатационные ряды: те же соединения, отказы определения
	// арендатора, отклонённый протокол v5 и отказы WebSocket (NFR-16).
	Metrics Metrics

	Logger *slog.Logger

	// PollTimeout вынесен полем ради тестов, как push.Options.Now: ожидание в
	// defaultPollTimeout на каждый случай растянуло бы прогон пакета. Ноль
	// означает defaultPollTimeout.
	PollTimeout time.Duration

	// PingInterval вынесен полем по той же причине: проверка heartbeat на
	// defaultPingInterval растянула бы прогон. Ноль означает
	// defaultPingInterval, сокращённый до OnlineTTL.
	PingInterval time.Duration

	// WSWriteTimeout вынесен полем по той же причине: ожидание
	// defaultWSWriteTimeout на каждое утверждение о зависшей записи растянуло
	// бы прогон. Ноль означает defaultWSWriteTimeout.
	WSWriteTimeout time.Duration

	// CloseGrace вынесен полем по той же причине. Ноль означает
	// defaultCloseGrace.
	CloseGrace time.Duration

	// ReadBodyTimeout — server.read_body_timeout: срок чтения тела запроса.
	// Ноль означает defaultReadBodyTimeout.
	ReadBodyTimeout time.Duration

	// MaxConnections и MaxConnectionsPerAddr — limits.max_connections и
	// limits.max_connections_per_addr: места соединений подписки на процесс и
	// на адрес клиента (ADR-0056). Ноль — без предела. Их транспорт читает
	// сам, а не спрашивает у ядра: места считаются на процесс, не на
	// арендатора, и ядро соединения до подписки не видит.
	MaxConnections        int
	MaxConnectionsPerAddr int

	// OnlineTTL — limits.online_ttl: метку присутствия продлевает pong на
	// ping, поэтому ping идёт не реже раза в OnlineTTL (defaultPingInterval,
	// ADR-0079). Ноль — без поправки на срок.
	OnlineTTL time.Duration
}

// Server — собранный транспорт процесса. Обработчик слушателя выдаётся
// отдельно на каждый набор маршрутов: один процесс поднимает произвольное число
// слушателей, и у каждого свой набор (FR-46).
type Server struct {
	core           *push.Core
	tenants        tenant.KeyResolver
	paths          config.Paths
	trusted        Allowlist
	counters       Counters
	metrics        Metrics
	log            *slog.Logger
	pollTimeout    time.Duration
	pingInterval   time.Duration
	wsWriteTimeout time.Duration
	closeGrace     time.Duration
	bodyTimeout    time.Duration

	// pongRenewal — срок продления меток незапрошенным pong (ADR-0055), по
	// умолчанию defaultPongRenewal. Шов теста, как acceptPause.
	pongRenewal time.Duration

	// slots — места соединений подписки (ADR-0056).
	slots *slots

	// sessions — живые WebSocket-сессии процесса. Считаются отдельно от
	// запросов: http.Server.Shutdown перехваченного соединения не видит
	// (ADR-0007).
	sessions *sessions

	// acceptPause — шов теста учёта сессии: зовётся сразу за
	// апгрейдом. В работе nil, и проверка на nil — вся его цена.
	acceptPause func()

	// repeats прореживает записи об отказах, которые приходят потоком
	// (logrepeat). Метрики считают каждый отказ.
	repeats *logrepeat.Repeats
}

func New(o Options) (*Server, error) {
	// Ядро и реестр арендаторов обязательны: без них первый запрос упёрся бы в
	// разыменование nil в горутине обработчика, то есть в оборванное
	// соединение без внятного сообщения. Отказ при сборке честнее (NFR-13).
	if o.Core == nil {
		return nil, errors.New("транспорт без ядра неработоспособен")
	}
	if o.Tenants == nil {
		return nil, errors.New("транспорт без реестра арендаторов неработоспособен")
	}

	trusted, err := NewAllowlist(o.TrustedProxies)
	if err != nil {
		return nil, err
	}

	s := &Server{
		sessions:       newSessions(),
		slots:          newSlots(o.MaxConnections, o.MaxConnectionsPerAddr),
		repeats:        logrepeat.New(logrepeat.DefaultWindow, nil),
		core:           o.Core,
		tenants:        o.Tenants,
		paths:          o.Paths,
		trusted:        trusted,
		counters:       o.Counters,
		metrics:        o.Metrics,
		log:            o.Logger,
		pollTimeout:    o.PollTimeout,
		pingInterval:   o.PingInterval,
		wsWriteTimeout: o.WSWriteTimeout,
		closeGrace:     o.CloseGrace,
		bodyTimeout:    o.ReadBodyTimeout,
		pongRenewal:    defaultPongRenewal,
	}
	if s.counters == nil {
		s.counters = nopCounters{}
	}
	if s.metrics == nil {
		s.metrics = nopMetrics{}
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.pollTimeout <= 0 {
		s.pollTimeout = defaultPollTimeout
	}
	if s.pingInterval <= 0 {
		s.pingInterval = defaultPingInterval
		if o.OnlineTTL > 0 {
			s.pingInterval = min(defaultPingInterval, o.OnlineTTL)
		}
	}
	if s.wsWriteTimeout <= 0 {
		s.wsWriteTimeout = defaultWSWriteTimeout
	}
	if s.closeGrace <= 0 {
		s.closeGrace = defaultCloseGrace
	}
	if s.bodyTimeout <= 0 {
		s.bodyTimeout = defaultReadBodyTimeout
	}
	return s, nil
}

// Свойства маршрутов: доверенность (FR-08) и класс ограничителя частоты
// (ADR-0018). Арендатор нужен каждому маршруту — его обвязка определяет до
// обработчика (route).
var (
	specSub = spec{
		name:         config.RouteSub,
		trust:        push.Untrusted,
		class:        push.RateSub,
		limited:      true,
		exposeCursor: true,
	}
	specWS = spec{
		name:    config.RouteSub + "/websocket",
		trust:   push.Untrusted,
		class:   push.RateSub,
		limited: true,
	}
	specPub  = spec{name: config.RoutePub, trust: push.Trusted, class: push.RatePub, limited: true}
	specRest = spec{name: config.RouteRest, trust: push.Untrusted, class: push.RateSub, limited: true}
)

// Handler собирает обработчик одного слушателя по его набору маршрутов.
// Порядок регистрации значим: выигрывает первое совпадение
// (site/content/docs/compatibility/routes.md §1.2).
func (s *Server) Handler(routes []string) (http.Handler, error) {
	rt := &router{
		refuse: s.refuseTarget, unparsable: s.refuseUnparsable, handshake: s.refuseHandshake,
		known: s.tenants.Known, unknownPrefix: s.reportUnknownPrefix,
		bodyTimeout: s.bodyTimeout,
	}
	for _, name := range routes {
		switch name {
		case config.RouteSub:
			// Точная запись апгрейда идёт первой: обычный GET на тот же путь
			// она пропускает дальше, в префиксные записи маршрута (FR-15).
			// Подписка обоих транспортов держит место соединения (ADR-0056).
			poll := s.route(specSub, s.held(TransportPolling, s.handleSubscribe))
			rt.addUpgrade(s.paths.SubWS, s.route(specWS, s.held(TransportWebSocket, s.handleWebSocket)))
			rt.add(s.paths.Sub, poll, http.MethodGet, http.MethodOptions)
			rt.add(s.paths.SubWS, poll, http.MethodGet, http.MethodOptions)
		case config.RoutePub:
			// POST — публикация, GET — статистика присутствия каналов
			// (site/content/docs/compatibility/routes.md §1.4, FR-52). Обработчики разные, поэтому и
			// записи роутера разные: у одного пути два метода с несовпадающим
			// поведением, а метод входит в ключ роутера наравне с путём.
			rt.add(s.paths.Pub, s.route(specPub, s.handlePublish), http.MethodPost)
			rt.add(s.paths.Pub, s.route(specPub, s.handleChannelStats), http.MethodGet)
		case config.RouteRest:
			rt.add(s.paths.Rest, s.route(specRest, s.handleCommands), http.MethodPost)
		default:
			return nil, fmt.Errorf("маршрут %q не поддерживается", name)
		}
	}
	return rt, nil
}
