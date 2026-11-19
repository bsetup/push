package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/tenant"
)

// Перечитывание работающим процессом: по SIGHUP — конфигурации (применяются
// арендаторы, FR-57, ADR-0070) и независимо от неё пар TLS слушателей (FR-63,
// ADR-0077), по расписанию — таблицы арендаторов. Всё ведёт одна горутина
// (reloader.run): Registry.Reload не идёт параллельно сам с собой, а чтение
// таблицы видит тот список арендаторов конфигурации, который положило
// последнее перечитывание.

// Reload — как serve перечитывает конфигурацию по SIGHUP.
type Reload struct {
	// Load собирает конфигурацию заново с окружением getenv и его перечнем
	// environ — снимком переменных BSPUSH_ процесса. Обязателен.
	Load func(getenv func(string) (string, bool), environ []string) (config.Config, []string, error)

	// Environ — окружение процесса при старте: из него берутся первый снимок
	// переменных BSPUSH_ и NOTIFY_SOCKET — сокет уведомлений systemd
	// (notify.go).
	Environ []string

	// RuntimeDir — каталог, где подкоманда reload оставляет свежее окружение
	// (RUNTIME_DIRECTORY юнита). Пусто — передачи нет: SIGHUP перечитывает
	// файлы с действующим снимком.
	RuntimeDir string

	// Hangups — сигналы перечитывания. serve подаёт канал, в который сам
	// перехватил SIGHUP до разбора конфигурации; свой канал подают и тесты.
	// nil — перехват ставит Run (catchHangups).
	Hangups <-chan os.Signal
}

// errNoConfigLoader — Run без загрузчика конфигурации: перечитывать нечем, и
// это отказ при старте, а не паника на первом SIGHUP.
var errNoConfigLoader = errors.New("перечитывание конфигурации: не передан загрузчик (Reload.Load)")

// catchHangups ставит перехват SIGHUP, если его не поставил вызывающий, и
// удаляет передачу окружения прошлого запуска. Перехват ставится первым делом:
// действие сигнала по умолчанию — завершение без мягкой остановки (ADR-0070,
// п. 9).
// Буфер в один сигнал: SIGHUP, пришедший во время старта, ждёт, пока старт
// закончится, а несколько подряд сливаются в одно перечитывание, которое и так
// прочтёт всё свежее. Возвращённая функция переводит сигнал в игнорируемый, а
// не возвращает ему действие по умолчанию: SIGHUP между возвратом Run и
// выходом процесса иначе завершил бы процесс.
//
// SIGHUP, уже ждущий в буфере, значит, что передача в каталоге может быть
// свежей: подкоманда reload оставляет её перед сигналом. Такую передачу не
// удаляют, её заберёт перечитывание. Под systemd так не бывает: reload до
// READY=1 юнита Type=notify systemd сливает с запуском, не запуская ExecReload.
func catchHangups(r Reload, log *slog.Logger) (<-chan os.Signal, func()) {
	hangups, release := r.Hangups, func() {}
	if hangups == nil {
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		hangups, release = hup, func() { signal.Ignore(syscall.SIGHUP) }
	}
	if len(hangups) == 0 {
		removeStaleHandoff(r.RuntimeDir, log)
	}
	return hangups, release
}

// reloader — состояние перечитывания. Им владеет одна горутина (run), поэтому
// поля без блокировки.
type reloader struct {
	// running — конфигурация, с которой процесс запущен: из свежей
	// применяются только арендаторы, пересаженные на её настройки.
	running config.Config
	load    func(getenv func(string) (string, bool), environ []string) (config.Config, []string, error)
	env     environment
	dir     string

	registry *tenant.Registry
	// listed — источник арендаторов конфигурации, applied — его действующий
	// список. listed = nil при tenants.source = "sql": арендаторов файла
	// процесс тогда не берёт.
	listed  *tenant.ConfigSource
	applied []config.Tenant

	// certs — держатели пар TLS слушателей; SIGHUP перечитывает их при
	// любом итоге арендаторов.
	certs *listenerCerts

	// interval — период перечитывания таблицы арендаторов и срок одной
	// перезагрузки реестра; ноль — таблицы нет.
	interval time.Duration

	// notify узнаёт о перечитывании по SIGHUP; nil — уведомлять некого.
	notify  *notifier
	metrics *stats.Metrics
	log     *slog.Logger
}

func newReloader(
	cfg config.Config,
	set tenantSet,
	certs *listenerCerts,
	r Reload,
	notify *notifier,
	metrics *stats.Metrics,
	log *slog.Logger,
) *reloader {
	rl := &reloader{
		running:  cfg,
		load:     r.Load,
		env:      snapshotEnv(r.Environ),
		dir:      r.RuntimeDir,
		registry: set.registry,
		listed:   set.listed,
		certs:    certs,
		notify:   notify,
		metrics:  metrics,
		log:      log,
	}
	if set.listed != nil {
		rl.applied = cfg.TenantList
	}
	if cfg.Tenants.Source != config.TenantSourceConfig {
		rl.interval = cfg.Tenants.ReloadInterval.Duration()
	}
	return rl
}

// run — горутина перечитывания: SIGHUP и, когда арендаторы приходят из
// таблицы, раз в tenants.reload_interval её перечитывание. stopping
// закрывается с началом остановки: SIGHUP после этого лишь оставляет запись,
// потому что уходящему процессу перечитывать незачем. Перехват при этом
// остаётся (см. catchHangups).
func (r *reloader) run(ctx context.Context, stopping <-chan struct{}, hangups <-chan os.Signal) {
	var tick <-chan time.Time
	if r.interval > 0 {
		ticker := time.NewTicker(r.interval)
		defer ticker.Stop()
		tick = ticker.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-hangups:
			select {
			case <-stopping:
				r.log.Warn("SIGHUP во время остановки: конфигурация не перечитывается")
			default:
				r.reloadOnHangup(ctx)
			}
		case <-tick:
			r.guarded(ctx, r.poll, func() { r.metrics.DriverFailed(stats.DriverTenants, tenantsOpReload) })
		}
	}
}

// reloadOnHangup — перечитывание по SIGHUP между RELOADING=1 и READY=1: пока
// оно идёт, systemd видит юнит reloading. READY=1 уходит при любом итоге, в том
// числе после паники, иначе юнит остался бы reloading до срока. Отказ
// арендаторов или пары TLS оставляет строку Status без текста ошибки (NFR-22);
// перечитывание без отказов её убирает. Перечитывание таблицы по расписанию
// systemd не касается (ADR-0071, п. 5).
func (r *reloader) reloadOnHangup(ctx context.Context) {
	r.notify.reloading()
	var out hangupOutcome
	r.guarded(ctx, func(ctx context.Context) { r.hangup(ctx, &out) },
		func() { r.metrics.ConfigReloaded(stats.ReloadRefused) })
	r.notify.ready(out.status())
}

// guarded исполняет одно перечитывание и переживает его панику (решение о
// панике долгоживущей горутины — docs/go-skills.md, golang-error-handling):
// загрузчик, упавший на правленом файле, или источник арендаторов не валят
// работающий процесс. Паника — запись error со стеком и отказ в счётчике
// count; источнику конфигурации возвращается действующий список, снимок
// окружения остаётся прежним, и цикл идёт дальше.
func (r *reloader) guarded(ctx context.Context, reload func(context.Context), count func()) {
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		if r.listed != nil {
			r.listed.Replace(r.applied)
		}
		count()
		r.log.Error("перечитывание арендаторов упало с паникой",
			slog.String("panic", fmt.Sprint(p)), slog.String("stack", string(debug.Stack())))
	}()
	reload(ctx)
}

// poll перечитывает таблицу арендаторов: запись правят на работающем
// процессе, и перезапуск ради нового портала был бы простоем. Отказ цикл не
// прекращает и действующий снимок не трогает: база бывает недоступна временно,
// а таблица опустошена по ошибке (пустой союз реестр отвергает, ADR-0067), и
// обслуживать известных арендаторов процесс обязан и в это время.
func (r *reloader) poll(ctx context.Context) {
	if err := r.reloadRegistry(ctx); err != nil && ctx.Err() == nil {
		r.metrics.DriverFailed(stats.DriverTenants, tenantsOpReload)
		r.log.Error("перезагрузка арендаторов не удалась", slog.Any("error", err))
	}
}

// reloadRegistry перечитывает источники реестра; с таблицей — не дольше
// одного периода её перечитывания (reloadWithin).
func (r *reloader) reloadRegistry(ctx context.Context) error {
	if r.interval > 0 {
		return reloadWithin(ctx, r.registry, r.interval)
	}
	return r.registry.Reload(ctx)
}

// reloadWithin перечитывает источники не дольше одного периода. Без общего
// срока чтение таблицы, не получившее ответа (у MySQL — до ReadTimeout пула,
// умолчание ioTimeout в sqldb, у PostgreSQL при обрыве сети срока нет), держало
// бы цикл молча: ни записи, ни счётчика, а правки таблицы не доходили бы до
// процесса. Перезагрузка, не уложившаяся до следующей по расписанию, ту всё
// равно пропустила бы, и это отказ.
func reloadWithin(ctx context.Context, registry *tenant.Registry, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return registry.Reload(ctx)
}
