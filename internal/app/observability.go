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

// Служебный слушатель процесса: метрики, здоровье и готовность. Живёт на
// отдельном адресе, а не на одном из [[listener]], сознательно: маршруты
// sub/pub/rest/stat — внешний контракт, который nginx проксирует наружу, а эти
// три — внутренняя поверхность эксплуатации (docs/deployment.md §8).

const (
	pathMetrics = "/metrics"
	pathHealthz = "/healthz"
	pathReadyz  = "/readyz"
)

// probeTimeout — предел одной проверки готовности. Ключа конфигурации у него
// нет: значение задаёт не эксплуатант, а смысл ответа — балансировщик, ждущий
// /readyz дольше пары секунд, всё равно считает узел мёртвым по своему
// таймауту.
const probeTimeout = 2 * time.Second

// probeOp — имя операции в счётчике отказов драйверов.
const probeOp = "ping"

// observabilityWriteTimeout — предел записи ответа служебного слушателя.
// Здесь он уместен, в отличие от [[listener]], где убил бы long-polling
// (docs/architecture.md §8): дампы pprof и выдача метрик конечны, а
// зависший сборщик метрик не должен держать соединение вечно. Минута — вдвое
// против профиля CPU по умолчанию (30 секунд): профиль длиннее срока записи
// net/http/pprof отвергает сам.
const observabilityWriteTimeout = 60 * time.Second

// pinger — драйвер глазами проверки готовности: доступен ли он прямо сейчас.
// Интерфейс объявлен здесь, у потребителя (NFR-08); драйверы удовлетворяют ему
// структурно, а сам метод входит в интерфейсы портов этого пакета — новый
// драйвер обязан уметь отвечать на этот вопрос, иначе /readyz молча считал бы
// его исправным.
type pinger interface {
	Ping(ctx context.Context) error
}

// ports — драйверы трёх портов глазами наблюдаемости.
type ports struct {
	store    pinger
	bus      pinger
	presence pinger
}

// probeInterval — период фоновой проверки драйверов. Метрика доступности обязана
// жить и там, где /readyz никто не опрашивает: установка с systemd и Prometheus,
// но без балансировщика, иначе видела бы вечные нули и читала их как «всё
// недоступно». Своего ключа конфигурации у периода нет — на наблюдаемое клиентом
// поведение он не влияет.
const probeInterval = 30 * time.Second

// observability — служебный слушатель: обработчик его путей и проверка портов.
type observability struct {
	mux     *http.ServeMux
	metrics *stats.Metrics
	ports   ports
	log     *slog.Logger

	// repeats прореживает записи об отказах pprof (pprof.go).
	repeats *logrepeat.Repeats
}

// ServeHTTP отдаёт запрос своему маршрутизатору. Тип отвечает и за обработчик, и
// за фоновую проверку: спрашивают они одно и то же, и разводить их по разным
// сущностям значило бы завести два места, где решается, что такое «доступен».
func (o *observability) ServeHTTP(w http.ResponseWriter, r *http.Request) { o.mux.ServeHTTP(w, r) }

// probe опрашивает все три порта и отражает результат в метриках. Вызывается
// фоновым циклом; тот же обход делает и /readyz на каждый запрос.
func (o *observability) probe(ctx context.Context) {
	o.checkAll(ctx)
}

// portStates — ответ одного обхода портов.
type portStates struct{ store, bus, presence bool }

// checkAll опрашивает три порта одновременно, каждый в пределах probeTimeout.
// Последовательный обход складывал бы сроки: зависший драйвер шины задерживал
// бы ответ о хранилище, а /readyz отвечал бы за три срока вместо одного, и
// балансировщик признал бы узел мёртвым по своему таймауту (П5-16).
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

// newObservability собирает обработчик служебного слушателя. Ошибку он
// возвращает ради pprof: список разрешённых сетей разбирается здесь же
// (ADR-0015), и неразбираемая запись — отказ при старте, а не открытый всем
// профилировщик.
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

	// http.ServeMux здесь уместен, в отличие от маршрутов внешнего контракта:
	// пути служебные, наши собственные, и воспроизводить на них правила
	// сопоставления оригинала незачем (docs/compatibility.md §1.2).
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

// healthz отвечает, пока процесс жив, и драйверов не касается вовсе. Разница с
// /readyz смысловая (NFR-17): перезапуск процесса из-за недоступной СУБД —
// это потеря всех живых подписок вдобавок к недоступной истории, а перезапуск
// и есть то, что делает с неотвечающим /healthz любой супервизор.
func (o *observability) healthz(w http.ResponseWriter, _ *http.Request) {
	writePlain(w, http.StatusOK, "ok\n")
}

// readyz опрашивает драйверы и отвечает, готов ли узел принимать нагрузку.
// Проверка идёт на каждый запрос, а не по фоновому расписанию: ответ обязан
// описывать текущее состояние, а не то, каким оно было в конце прошлого тика.
func (o *observability) readyz(w http.ResponseWriter, r *http.Request) {
	// Готовность решает только хранилище: узел с мёртвой шиной или мёртвым
	// присутствием продолжает обслуживать своих подписчиков, и выводить его из
	// ротации значило бы отнять у них последний работающий узел (ADR-0027).
	st := o.checkAll(r.Context())

	status := http.StatusOK
	if !st.store {
		status = http.StatusServiceUnavailable
	}
	// Тело называет порты и их состояние, но не текст ошибки драйвера: в нём
	// бывает строка подключения с паролем, а /readyz читают снаружи процесса
	// (NFR-22).
	writePlain(w, status, fmt.Sprintf("%s: %s\n%s: %s\n%s: %s\n",
		stats.DriverStore, state(st.store),
		stats.DriverBus, state(st.bus),
		stats.DriverPresence, state(st.presence)))
}

// check опрашивает один драйвер и отражает результат в метриках: gauge — это
// состояние, счётчик — событие. Драйвер, моргнувший между двумя опросами, по
// одному только gauge был бы неотличим от исправного (NFR-13).
func (o *observability) check(ctx context.Context, name string, p pinger) bool {
	if p == nil {
		// Порта нет — проверять нечего. Такой конфигурации не бывает: все три
		// драйвера собираются до слушателей, и отсутствие любого валит старт.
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

// writePlain отдаёт служебный ответ. Заголовков внешнего контракта здесь нет
// вовсе: эту поверхность читает эксплуатация, а не клиент портала.
func writePlain(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}
