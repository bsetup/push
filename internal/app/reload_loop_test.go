package app

import (
	"context"
	"log/slog"
	"os"
	"strings"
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

// overlapSource — «таблица» арендаторов, чтение которой длится и замечает
// чтение, начатое поверх незаконченного. Законченные чтения считаются по
// поводу: чтение, первое после загрузки конфигурации (её загрузчик взводит
// hangup), — чтение SIGHUP, прочие — по расписанию.
type overlapSource struct {
	hangup                                   atomic.Bool
	byHangup, bySchedule, inflight, overlaps atomic.Int32
}

func (s *overlapSource) Load(context.Context) ([]tenant.Tenant, error) {
	byHangup := s.hangup.Swap(false)
	if s.inflight.Add(1) > 1 {
		s.overlaps.Add(1)
	}
	// Часы пузыря synctest — виртуальные: чтение длится, не задерживая тест.
	time.Sleep(10 * time.Millisecond)
	s.inflight.Add(-1)
	if byHangup {
		s.byHangup.Add(1)
	} else {
		s.bySchedule.Add(1)
	}
	return []tenant.Tenant{{ID: "portal-db", Key: "k", Enabled: true, PublishAuth: "network"}}, nil
}

// bothConfig — конфигурация с арендаторами файла и таблицы (source = "both"),
// перечитывающая таблицу раз в 15 мс; арендаторы — ids, способ защиты
// публикации объявлен у каждого (FR-62).
func bothConfig(t *testing.T, ids ...string) config.Config {
	t.Helper()
	var src strings.Builder
	src.WriteString("[tenants]\nsource = \"both\"\ndsn = \"/tmp/tenants.db\"\nreload_interval = \"15ms\"\n" +
		"[store]\ndriver = \"memory\"\n")
	for _, id := range ids {
		src.WriteString("[[tenant]]\nid = \"" + id + "\"\nkey = \"k\"\npublish_auth = \"network\"\n")
	}
	cfg, _, err := config.Parse([]byte(src.String()), func(string) (string, bool) { return "", false })
	require.NoErrorf(t, err, "тестовая конфигурация обязана разбираться: %v", err)
	return cfg
}

// SIGHUP и перечитывание таблицы по расписанию ведёт одна горутина:
// Registry.Reload не идёт параллельно сам с собой, и перечитывание таблицы,
// пришедшее во время SIGHUP, не применяет снимок, собранный до подмены списка
// арендаторов конфигурации (FR-57). Чтение «таблицы» длится, а SIGHUP идут
// чаще её периода — разнеси их по горутинам, чтения наложились бы.
//
// Итог не зависит от случайного выбора select: SIGHUP приходят быстрее, чем
// длится чтение, и почти в каждом select цикла готовы и SIGHUP, и тик —
// расписание может не выиграть ни разу, — а последний SIGHUP ждёт в буфере,
// пока цикл читает для предпоследнего. При отмене контекста сразу после его
// отправки select мог бы выбрать ctx.Done(), и цикл завершился бы без
// обработки остающегося в буфере сигнала. Поэтому отмена — только после
// того, как прочли все SIGHUP,
// а за ними — расписание: после последнего SIGHUP тику не с кем соревноваться,
// и снимок, оставшийся в реестре, собрало расписание.
func TestHangupAndDatabaseReloadShareOneLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		running := bothConfig(t, "portal-a")
		listed := tenant.NewConfigSource(running.TenantList)
		db := &overlapSource{}
		registry := tenant.NewRegistry(tenant.DefaultFromConfig(running), listed, db)
		fresh := bothConfig(t, "portal-a", "portal-b")
		reload := Reload{Load: func(func(string) (string, bool), []string) (config.Config, []string, error) {
			db.hangup.Store(true)
			return fresh, nil, nil
		}}
		r := newReloader(running, tenantSet{registry: registry, listed: listed}, nil, reload, nil, stats.NewMetrics(),
			slog.New(slog.DiscardHandler))
		hangups := make(chan os.Signal, 1)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.run(ctx, nil, hangups)
		}()

		const signals = 10
		for range signals {
			hangups <- syscall.SIGHUP
			time.Sleep(7 * time.Millisecond)
		}
		assert.EventuallyWithTf(t, func(c *assert.CollectT) {
			assert.EqualValuesf(c, signals, db.byHangup.Load(), "каждый из %d SIGHUP читает таблицу", signals)
		}, time.Second, time.Millisecond, "таблицу читает каждый SIGHUP")
		scheduled := db.bySchedule.Load()
		assert.Eventuallyf(t, func() bool { return db.bySchedule.Load() > scheduled }, time.Second, time.Millisecond,
			"после последнего SIGHUP таблицу читает расписание (прочтений до того: %d)", scheduled)
		cancel()
		<-done

		assert.Zerof(t, db.overlaps.Load(), "чтения таблицы не накладываются (SIGHUP: %d, расписание: %d)",
			db.byHangup.Load(), db.bySchedule.Load())
		var ids []string
		for _, tn := range registry.All() {
			ids = append(ids, tn.ID)
		}
		assert.Equalf(t, []string{"portal-a", "portal-b", "portal-db"}, ids,
			"portal-b, применённый SIGHUP, пережил перечитывания таблицы")
	})
}
