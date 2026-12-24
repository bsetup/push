package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"bsetup-push/internal/config"
	"bsetup-push/internal/logrepeat"
	"bsetup-push/internal/stats"
)

const (
	pathMetrics = "/metrics"
	pathHealthz = "/healthz"
	pathReadyz  = "/readyz"
)

const probeTimeout = 2 * time.Second

const probeOp = "ping"

// pprof отклоняет профиль длиннее WriteTimeout; CPU-профиль по умолчанию
// длится 30 секунд.
const observabilityWriteTimeout = 60 * time.Second

type pinger interface {
	Ping(ctx context.Context) error
}

type ports struct {
	store    pinger
	bus      pinger
	presence pinger
}

const probeInterval = 30 * time.Second

type observability struct {
	mux     *http.ServeMux
	metrics *stats.Metrics
	ports   ports
	log     *slog.Logger

	repeats *logrepeat.Repeats
}

func (o *observability) ServeHTTP(w http.ResponseWriter, r *http.Request) { o.mux.ServeHTTP(w, r) }

func (o *observability) probe(ctx context.Context) {
	o.checkAll(ctx)
}

type portStates struct{ store, bus, presence bool }

// Параллельный опрос не складывает сроки зависших драйверов.
func (o *observability) checkAll(ctx context.Context) portStates {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	var (
		st portStates
		wg sync.WaitGroup
	)
	ask := func(dst *bool, name string, p pinger) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			*dst = o.check(ctx, name, p)
		}()
	}
	ask(&st.store, stats.DriverStore, o.ports.store)
	ask(&st.bus, stats.DriverBus, o.ports.bus)
	ask(&st.presence, stats.DriverPresence, o.ports.presence)
	wg.Wait()
	return st
}

func newObservability(
	cfg config.Observability,
	m *stats.Metrics,
	p ports,
	logger *slog.Logger,
) (*observability, error) {
	o := &observability{metrics: m, ports: p, log: logger, repeats: logrepeat.New(logrepeat.DefaultWindow, nil)}
	if o.log == nil {
		o.log = slog.Default()
	}

	mux := http.NewServeMux()
	mux.Handle(pathMetrics, m.Handler())
	mux.HandleFunc(pathHealthz, o.healthz)
	mux.HandleFunc(pathReadyz, o.readyz)
	if err := o.registerPprof(mux, cfg); err != nil {
		return nil, err
	}
	o.mux = mux
	return o, nil
}

// Недоступность СУБД не должна приводить к перезапуску и потере подписок.
func (o *observability) healthz(w http.ResponseWriter, _ *http.Request) {
	writePlain(w, http.StatusOK, "ok\n")
}

func (o *observability) readyz(w http.ResponseWriter, r *http.Request) {
	// Без шины или присутствия узел ещё обслуживает подписчиков (ADR-0027).
	st := o.checkAll(r.Context())

	status := http.StatusOK
	if !st.store {
		status = http.StatusServiceUnavailable
	}
	// Ошибки драйверов могут содержать пароли и не попадают в /readyz (NFR-22).
	writePlain(w, status, fmt.Sprintf("%s: %s\n%s: %s\n%s: %s\n",
		stats.DriverStore, state(st.store),
		stats.DriverBus, state(st.bus),
		stats.DriverPresence, state(st.presence)))
}

// Счётчик фиксирует отказы, исчезнувшие до следующего опроса gauge.
func (o *observability) check(ctx context.Context, name string, p pinger) bool {
	if p == nil {
		return true
	}
	err := p.Ping(ctx)
	o.metrics.DriverUp(name, err == nil)
	if err != nil {
		o.metrics.DriverFailed(name, probeOp)
		o.log.Error("драйвер недоступен", slog.String("port", name), slog.Any("error", err))
	}
	return err == nil
}

func state(ok bool) string {
	if ok {
		return "ok"
	}
	return "fail"
}

func writePlain(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}
