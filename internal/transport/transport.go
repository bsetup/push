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

const defaultPollTimeout = 40 * time.Second

const defaultPingInterval = 120 * time.Second

// Переполнение очереди не ловит зависшую запись: сообщение уже взято писателем.
const defaultWSWriteTimeout = 10 * time.Second

const defaultCloseGrace = time.Second

const defaultReadBodyTimeout = 30 * time.Second

const lastIDGrace = time.Second

type Options struct {
	Core    *push.Core
	Tenants tenant.KeyResolver
	Paths   config.Paths

	TrustedProxies []string

	Counters Counters

	Metrics Metrics

	Logger *slog.Logger

	PollTimeout time.Duration

	PingInterval time.Duration

	WSWriteTimeout time.Duration

	CloseGrace time.Duration

	ReadBodyTimeout time.Duration

	MaxConnections        int
	MaxConnectionsPerAddr int

	OnlineTTL time.Duration
}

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

	pongRenewal time.Duration

	slots *slots

	sessions *sessions

	// acceptPause позволяет тесту задержать сессию сразу после апгрейда.
	acceptPause func()

	repeats *logrepeat.Repeats
}

func New(o Options) (*Server, error) {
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

func (s *Server) Handler(routes []string) (http.Handler, error) {
	rt := &router{
		refuse: s.refuseTarget, unparsable: s.refuseUnparsable, handshake: s.refuseHandshake,
		known: s.tenants.Known, unknownPrefix: s.reportUnknownPrefix,
		bodyTimeout: s.bodyTimeout,
	}
	for _, name := range routes {
		switch name {
		case config.RouteSub:
			poll := s.route(specSub, s.held(TransportPolling, s.handleSubscribe))
			rt.addUpgrade(s.paths.SubWS, s.route(specWS, s.held(TransportWebSocket, s.handleWebSocket)))
			rt.add(s.paths.Sub, poll, http.MethodGet, http.MethodOptions)
			rt.add(s.paths.SubWS, poll, http.MethodGet, http.MethodOptions)
		case config.RoutePub:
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
