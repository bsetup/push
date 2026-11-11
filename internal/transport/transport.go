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
// принадлежит внешнему контракту (FR-13, docs/compatibility.md §1.5) и ключа
// конфигурации не имеет: клиент модуля pull рассчитывает ровно на него.
const defaultPollTimeout = 40 * time.Second

// defaultPingInterval — период ping на WebSocket-соединении. Значение
// принадлежит внешнему контракту (FR-16, docs/compatibility.md §8.1) и ключа
// конфигурации не имеет: отсутствие pong к следующему ping рвёт соединение, и
// менять этот срок означало бы менять срок обнаружения мёртвого клиента.
const defaultPingInterval = 120 * time.Second

// defaultWSWriteTimeout — предел одной записи в WebSocket-соединение. Ключа
// конфигурации у него нет: значение задаёт не эксплуатант, а тот же компромисс,
// что и у размера буфера писателя (ADR-0005), — сколько сервер готов ждать
// клиента, переставшего читать. Клиент, набивший окно TCP, иначе держал бы
// писателя, буфер и сессию бесконечно, и переполнение буфера этот случай не
// ловит: очередь пуста, потому что сообщение уже забрал писатель.
const defaultWSWriteTimeout = 10 * time.Second

// defaultCloseGrace — сколько закрытие WebSocket ждёт ответного кадра
// клиента. Ключа конфигурации у срока нет: исправный клиент отвечает за одно
// время доставки, а молчащего ждать незачем — он и так узнает о закрытии по
// обрыву (П6-04).
const defaultCloseGrace = time.Second

// defaultReadBodyTimeout — срок чтения тела, когда он не задан: умолчание
// server.read_body_timeout.
const defaultReadBodyTimeout = 30 * time.Second

// lastIDGrace — срок чтения последнего идентификатора канала, когда контекст
// запроса уже отменён (остановка процесса). Короткий намеренно: ответ и так
// отдаётся вдогонку, и растягивать остановку ради заголовка незачем.
const lastIDGrace = time.Second

// Options — зависимости транспорта. Собираются в DI-корне (internal/app), а не
// по конструкторам (docs/development.md §4).
type Options struct {
	Core    *push.Core
	Tenants tenant.KeyResolver
	Paths   config.Paths

	// TrustedProxies — сети обратных прокси в нотации CIDR: только их заголовку
	// X-Forwarded-For можно верить при определении адреса клиента (NFR-20).
	TrustedProxies []string

	// Counters — счётчики процесса. Транспорт ведёт две их части: живые
	// соединения по транспортам и суточные запросы по имени команды.
	Counters Counters

	// Metrics — эксплуатационные ряды: те же соединения, отказы резолюции
	// арендатора, отклонённый протокол v5 и отказы WebSocket (NFR-16).
	Metrics Metrics

	Logger *slog.Logger

	// PollTimeout вынесен полем ради тестов — по той же причине, что
	// hub.Options.Buffer и push.Options.Now: сорок секунд ожидания на каждый
	// случай означали бы часовой прогон пакета. Ноль означает боевое значение.
	PollTimeout time.Duration

	// PingInterval вынесен полем по той же причине: проверять heartbeat на
	// боевых двух минутах означало бы прогон пакета длиной в четыре. Ноль
	// означает боевое значение.
	PingInterval time.Duration

	// WSWriteTimeout вынесен полем по той же причине: ждать боевые десять секунд
	// на каждое утверждение о зависшей записи означало бы минуты прогона. Ноль
	// означает боевое значение.
	WSWriteTimeout time.Duration

	// CloseGrace вынесен полем по той же причине. Ноль означает боевое
	// значение.
	CloseGrace time.Duration

	// ReadBodyTimeout — server.read_body_timeout: срок чтения тела запроса
	// (П3-07). Ноль означает умолчание конфигурации — 30 секунд.
	ReadBodyTimeout time.Duration
}

// Counters — счётчики процесса глазами транспорта (docs/compatibility.md §9.2).
// Живые соединения считает он, а не реестр соединений: транспорт у соединения
// знает только транспорт, и протаскивать этот признак через ядро в hub
// пришлось бы ради единственного счётчика. Интерфейс объявлен здесь, у
// потребителя (NFR-08); ведёт счётчики internal/stats.
type Counters interface {
	// Request считает команду по имени: incomingMessages, channelStats,
	// serverStats.
	Request(command string)

	WebSocketOpened()
	WebSocketClosed()
	PollingOpened()
	PollingClosed()
}

// nopCounters — счётчики процесса, которых нет: транспорт собирается и без
// статистики, а разыменование nil на каждом соединении стоило бы дороже
// пустого вызова.
type nopCounters struct{}

func (nopCounters) Request(string)   {}
func (nopCounters) WebSocketOpened() {}
func (nopCounters) WebSocketClosed() {}
func (nopCounters) PollingOpened()   {}
func (nopCounters) PollingClosed()   {}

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

	// pongRenewal — срок продления меток незапрошенным pong (ADR-0055); поле,
	// а не константа, — шов теста, как и acceptPause.
	pongRenewal time.Duration

	// sessions — живые WebSocket-сессии процесса. Считаются отдельно от
	// запросов: http.Server.Shutdown перехваченного соединения не видит вовсе
	// (ADR-0007).
	sessions *sessions

	// acceptPause — шов теста учёта сессии (П11-11): зовётся сразу за
	// апгрейдом. В работе nil, и проверка на nil — вся его цена.
	acceptPause func()

	// repeats прореживает записи об отказах, которые приходят потоком:
	// протокол v5 и неканонический путь (logrepeat). Метрики считают каждый.
	repeats *logrepeat.Repeats
}

func New(o Options) (*Server, error) {
	// Ядро и реестр арендаторов — обязательные зависимости: без них первый же
	// запрос упёрся бы в разыменование nil в горутине обработчика, то есть в
	// оборванное соединение без единого внятного сообщения. Отказ при сборке
	// честнее (NFR-13).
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

// Свойства маршрутов: доверенность (FR-08), класс ограничителя частоты
// (ADR-0018) и то, нужен ли маршруту арендатор.
//
// Маршрут stat арендатора не требует: запись /server-stat/ описывает процесс, а
// не портал (docs/compatibility.md §9.2), и требовать на нём clientId в
// мультиарендной установке значило бы отвечать 4025 на диагностический запрос.
// Ограничителя частоты у него по той же причине нет — классов ровно два, и оба
// заданы поарендно (docs/configuration.md §5).
var (
	specSub  = spec{name: config.RouteSub, trust: push.Untrusted, class: push.RateSub, limited: true, needTenant: true}
	specWS   = spec{name: config.RouteSub + "/websocket", trust: push.Untrusted, class: push.RateSub, limited: true, needTenant: true}
	specPub  = spec{name: config.RoutePub, trust: push.Trusted, class: push.RatePub, limited: true, needTenant: true}
	specRest = spec{name: config.RouteRest, trust: push.Untrusted, class: push.RateSub, limited: true, needTenant: true}
	specStat = spec{name: config.RouteStat, trust: push.Trusted}
)

// Handler собирает обработчик одного слушателя по его набору маршрутов.
// Порядок регистрации значим: выигрывает первое совпадение
// (docs/compatibility.md §1.2).
func (s *Server) Handler(routes []string) (http.Handler, error) {
	rt := &router{refuse: s.refuseTarget, unparsable: s.refuseUnparsable, handshake: s.refuseHandshake}
	for _, name := range routes {
		switch name {
		case config.RouteSub:
			// Точная запись апгрейда идёт первой: обычный GET на тот же путь
			// она пропускает дальше, в префиксные записи маршрута (FR-15).
			rt.addUpgrade(s.paths.SubWS, s.route(specWS, s.handleWebSocket))
			rt.add(s.paths.Sub, s.route(specSub, s.handleSubscribe), http.MethodGet, http.MethodOptions)
			rt.add(s.paths.SubWS, s.route(specSub, s.handleSubscribe), http.MethodGet, http.MethodOptions)
		case config.RoutePub:
			// POST — публикация, GET — статистика присутствия каналов
			// (docs/compatibility.md §1.4, FR-52). Обработчики разные, поэтому и
			// записи роутера разные: у одного пути два метода с несовпадающим
			// поведением, а метод входит в ключ роутера наравне с путём.
			rt.add(s.paths.Pub, s.route(specPub, s.handlePublish), http.MethodPost)
			rt.add(s.paths.Pub, s.route(specPub, s.handleChannelStats), http.MethodGet)
		case config.RouteRest:
			rt.add(s.paths.Rest, s.route(specRest, s.handleCommands), http.MethodPost)
		case config.RouteStat:
			rt.add(s.paths.Stat, s.route(specStat, s.handleServerStats), http.MethodGet)
		default:
			return nil, fmt.Errorf("маршрут %q не поддерживается", name)
		}
	}
	return rt, nil
}
