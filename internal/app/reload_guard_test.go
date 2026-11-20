package app

import (
	"context"
	"log/slog"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/tenant"
)

// Решения о сбоях горутины перечитывания: паника, отказ реестра, остановка
// посреди перечитывания, Run без загрузчика.

// loopUnderTest — горутина перечитывания с набором арендаторов set,
// загрузчиком load и журналом в out. Останавливается вместе с тестом.
type loopUnderTest struct {
	hangups chan os.Signal
	metrics *stats.Metrics
	out     *syncBuffer
	cancel  context.CancelFunc
	done    chan struct{}
}

func startLoop(t *testing.T, running config.Config, set tenantSet,
	load func(func(string) (string, bool), []string) (config.Config, []string, error),
) *loopUnderTest {
	t.Helper()
	l := &loopUnderTest{hangups: make(chan os.Signal, 1), metrics: stats.NewMetrics(), out: &syncBuffer{},
		done: make(chan struct{})}
	r := newReloader(running, set, nil, Reload{Load: load}, nil, l.metrics, slog.New(slog.NewJSONHandler(l.out, nil)))
	var ctx context.Context
	ctx, l.cancel = context.WithCancel(t.Context())
	go func() {
		defer close(l.done)
		r.run(ctx, nil, l.hangups)
	}()
	return l
}

// stop останавливает горутину и ждёт её.
func (l *loopUnderTest) stop() {
	l.cancel()
	<-l.done
}

// Паника загрузчика (например, на правленом файле) не валит процесс
// (ADR-0070, п. 10): она оставляет запись, считается отказом, и горутина
// перечитывания принимает следующий SIGHUP.
func TestHangupPanicIsRefusedAndLoopGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Арендаторы — только из конфигурации: таблицы и её расписания здесь
		// нет, перечитывание идёт лишь по SIGHUP.
		running := bothConfig(t, "portal-a")
		running.Tenants.Source, running.Tenants.DSN = config.TenantSourceConfig, ""
		listed := tenant.NewConfigSource(running.TenantList)
		registry := tenant.NewRegistry(tenant.DefaultFromConfig(running), listed)
		var calls atomic.Int32
		l := startLoop(t, running, tenantSet{registry: registry, listed: listed},
			func(func(string) (string, bool), []string) (config.Config, []string, error) {
				if calls.Add(1) == 1 {
					panic("загрузчик споткнулся")
				}
				return running, nil, nil
			})
		defer l.stop()

		l.hangups <- syscall.SIGHUP
		synctest.Wait()
		l.hangups <- syscall.SIGHUP
		synctest.Wait()

		body := scrapeHandler(t, l.metrics)
		assert.Containsf(t, body, `bsetup_push_config_reloads_total{result="refused"} 1`, "паника — отказ")
		assert.Containsf(t, body, `bsetup_push_config_reloads_total{result="applied"} 1`,
			"следующий SIGHUP горутина принимает")
		assert.Containsf(t, l.out.String(), "перечитывание арендаторов упало с паникой",
			"паника оставляет запись, журнал: %s", l.out.String())
	})
}

// conflictSource — «таблица» арендаторов, строка которой занимает clientId
// client-b, пока conflict — истина.
type conflictSource struct{ conflict atomic.Bool }

func (s *conflictSource) Load(context.Context) ([]tenant.Tenant, error) {
	clientID := "client-db"
	if s.conflict.Load() {
		clientID = "client-b"
	}
	return []tenant.Tenant{{ID: "portal-db", Key: "k", ClientID: clientID, Enabled: true, PublishAuth: "network"}}, nil
}

// Набор, который реестр отверг (clientId арендатора файла занят строкой
// таблицы), источнику возвращается прежним (ADR-0070, п. 5): иначе
// перечитывание таблицы по расписанию, когда строку поправят, применило бы
// отвергнутый набор без записи и счётчика перечитывания конфигурации.
func TestRefusedRegistryReloadRestoresTenantList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		running := bothConfig(t, "portal-a")
		listed := tenant.NewConfigSource(running.TenantList)
		db := &conflictSource{}
		db.conflict.Store(true)
		registry := tenant.NewRegistry(tenant.DefaultFromConfig(running), listed, db)
		fresh := bothConfig(t, "portal-a", "portal-b")
		fresh.TenantList[1].ClientID = "client-b"
		l := startLoop(t, running, tenantSet{registry: registry, listed: listed},
			func(func(string) (string, bool), []string) (config.Config, []string, error) { return fresh, nil, nil })
		defer l.stop()
		l.hangups <- syscall.SIGHUP
		synctest.Wait()
		require.Containsf(t, scrapeHandler(t, l.metrics), `bsetup_push_config_reloads_total{result="refused"} 1`,
			"занятый clientId обязан отвергать перечитывание")
		db.conflict.Store(false)

		time.Sleep(20 * time.Millisecond) // период таблицы — 15 мс
		synctest.Wait()

		var ids []string
		for _, tn := range registry.All() {
			ids = append(ids, tn.ID)
		}
		assert.Equalf(t, []string{"portal-a", "portal-db"}, ids,
			"перечитывание таблицы не применяет набор, отвергнутый перечитыванием конфигурации")
	})
}

// Перезагрузка реестра, прерванная остановкой процесса посреди SIGHUP, не
// отказ набора: нет ни записи «отвергнуто», ни приращения счётчика.
func TestHangupCutByShutdownIsNotARefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		running := bothConfig(t, "portal-a")
		listed := tenant.NewConfigSource(running.TenantList)
		registry := tenant.NewRegistry(tenant.DefaultFromConfig(running), listed, &hangingSource{})
		running.Tenants.ReloadInterval = config.Duration(time.Hour)
		l := startLoop(t, running, tenantSet{registry: registry, listed: listed},
			func(func(string) (string, bool), []string) (config.Config, []string, error) { return running, nil, nil })
		l.hangups <- syscall.SIGHUP
		synctest.Wait()

		l.stop()

		assert.Containsf(t, scrapeHandler(t, l.metrics), `bsetup_push_config_reloads_total{result="refused"} 0`,
			"прерванное остановкой перечитывание отказом не считается")
		assert.NotContainsf(t, l.out.String(), reloadRefused, "и записи об отказе нет: %s", l.out.String())
	})
}

// Run без загрузчика конфигурации отказывает при старте (ADR-0070, п. 9):
// перечитывать было бы нечем, и первый SIGHUP иначе кончился бы паникой.
func TestRunRefusesToStartWithoutConfigLoader(t *testing.T) {
	err := Run(t.Context(), runConfig(t, "127.0.0.1:0"), nil, &syncBuffer{}, Reload{})

	require.ErrorIsf(t, err, errNoConfigLoader, "Run без загрузчика обязан отказывать: %v", err)
}

// panicSource — «таблица» арендаторов, чтение которой падает с паникой, пока
// panics — истина.
type panicSource struct{ panics atomic.Bool }

func (s *panicSource) Load(context.Context) ([]tenant.Tenant, error) {
	if s.panics.Load() {
		panic("источник арендаторов споткнулся")
	}
	return []tenant.Tenant{{ID: "portal-db", Key: "k", Enabled: true, PublishAuth: "network"}}, nil
}

// Паника применения арендаторов не стирает отказ пары TLS, случившийся раньше
// в том же SIGHUP: строка Status называет оба отказа (ADR-0071, ADR-0077).
func TestPanickedTenantApplyKeepsRefusedTLSPairInStatus(t *testing.T) {
	running := bothConfig(t, "portal-a")
	listed := tenant.NewConfigSource(running.TenantList)
	db := &panicSource{}
	db.panics.Store(true)
	registry := tenant.NewRegistry(tenant.DefaultFromConfig(running), listed, db)
	certFile, keyFile, _ := selfSignedCert(t)
	running.Listeners = []config.Listener{{Address: "127.0.0.1:0", TLS: config.TLS{CertFile: certFile, KeyFile: keyFile}}}
	metrics := stats.NewMetrics()
	log := slog.New(slog.NewJSONHandler(&syncBuffer{}, nil))
	certs, err := loadListenerCerts(running.Listeners, metrics, log)
	require.NoErrorf(t, err, "действующая пара TLS обязана загрузиться: %v", err)
	require.NoErrorf(t, os.WriteFile(certFile, []byte("не PEM"), 0o600),
		"подмена сертификата на нечитаемый")

	var states []string
	notify := &notifier{socket: "@test", log: log, post: func(state string) error {
		states = append(states, state)
		return nil
	}}
	r := newReloader(running, tenantSet{registry: registry, listed: listed}, certs,
		Reload{Load: func(func(string) (string, bool), []string) (config.Config, []string, error) {
			return running, nil, nil
		}}, notify, metrics, log)

	r.reloadOnHangup(t.Context())

	assert.Equalf(t, []string{reloadingState, "READY=1\nSTATUS=" + bothRefusedStatus}, states,
		"паника арендаторов сохраняет в Status и их отказ, и уже случившийся отказ пары TLS")
}

// Паника посреди перезагрузки реестра, после того как источнику положен
// свежий список, возвращает источнику прежний (ADR-0070, п. 10): иначе
// перечитывание таблицы по расписанию применило бы набор, перечитывание
// которого отказало.
func TestPanicDuringRegistryReloadRestoresTenantList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		running := bothConfig(t, "portal-a")
		listed := tenant.NewConfigSource(running.TenantList)
		db := &panicSource{}
		db.panics.Store(true)
		registry := tenant.NewRegistry(tenant.DefaultFromConfig(running), listed, db)
		fresh := bothConfig(t, "portal-a", "portal-b")
		l := startLoop(t, running, tenantSet{registry: registry, listed: listed},
			func(func(string) (string, bool), []string) (config.Config, []string, error) { return fresh, nil, nil })
		defer l.stop()
		l.hangups <- syscall.SIGHUP
		synctest.Wait()
		require.Containsf(t, scrapeHandler(t, l.metrics), `bsetup_push_config_reloads_total{result="refused"} 1`,
			"паника реестра обязана отвергать перечитывание")
		db.panics.Store(false)

		time.Sleep(20 * time.Millisecond) // период таблицы — 15 мс
		synctest.Wait()

		var ids []string
		for _, tn := range registry.All() {
			ids = append(ids, tn.ID)
		}
		assert.Equalf(t, []string{"portal-a", "portal-db"}, ids,
			"перечитывание таблицы не применяет набор, перечитывание которого упало с паникой")
	})
}
