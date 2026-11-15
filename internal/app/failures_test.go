package app

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/tenant"
)

// Отказы, которые процесс переживает, не молчат (NFR-13): у каждого есть
// запись в журнале, счётчик или то и другое. Таблица отказов с тестом на
// строку — docs/traceability.md, таблица «Отказы и их следы (NFR-13)».

// failingSource — источник арендаторов, который не отвечает.
type failingSource struct{}

func (failingSource) Load(context.Context) ([]tenant.Tenant, error) {
	return nil, errors.New("база арендаторов недоступна")
}

// Отказ перезагрузки арендаторов не останавливает цикл и не трогает
// действующий снимок, но виден: запись error и счётчик отказов драйвера
// tenants/reload.
func TestTenantReloadFailureIsLoggedAndCounted(t *testing.T) {
	m := stats.NewMetrics()
	out := &syncBuffer{}
	reg := tenant.NewRegistry(tenant.Default{Algo: "sha1"}, failingSource{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r := &reloader{
			registry: reg,
			interval: 5 * time.Millisecond,
			metrics:  m,
			log:      slog.New(slog.NewJSONHandler(out, nil)),
		}
		r.run(ctx, nil, nil)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	require.Eventuallyf(t, func() bool {
		return strings.Contains(scrapeHandler(t, m), `bsetup_push_driver_errors_total{driver="tenants",op="reload"}`)
	}, 2*time.Second, 5*time.Millisecond, "отказ перезагрузки арендаторов обязан считаться")
	if !assert.Eventually(t, func() bool {
		return strings.Contains(out.String(), "перезагрузка арендаторов не удалась")
	},
		2*time.Second, 5*time.Millisecond) {
		// Журнал собирается после ожидания: аргументы Eventuallyf вычисляются
		// до него, и в сообщении был бы журнал на момент вызова.
		t.Fatalf("отказ перезагрузки арендаторов обязан оставить запись, журнал: %s", out.String())
	}
}

// Разрыв подписки шины виден и записью, и счётчиком разрывов: таблица фабрик
// заводит шов драйвера на метрику процесса (NFR-16). Redis для этого не нужен
// — достаточно закрытого порта.
func TestBusDisconnectIsLoggedAndCounted(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoErrorf(t, err, "тесту нужен свободный порт")
	address := ln.Addr().String()
	require.NoError(t, ln.Close())

	m := stats.NewMetrics()
	out := &syncBuffer{}
	bus, err := busFactories[config.DriverRedis](t.Context(), config.Driver{
		Name: config.DriverRedis, DSN: "redis://" + address, OpTimeout: config.Duration(200 * time.Millisecond),
	}, driverDeps{Origin: "host-1-1-test", Metrics: m, Logger: slog.New(slog.NewJSONHandler(out, nil))})
	require.NoErrorf(t, err, "шина собирается без связи с Redis (ADR-0035)")
	t.Cleanup(func() { _ = bus.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	_, err = bus.Subscribe(ctx)
	require.NoErrorf(t, err, "недоступный Redis подписку не отменяет")

	require.Eventuallyf(t, func() bool {
		return strings.Contains(scrapeHandler(t, m), "bsetup_push_bus_disconnect_total 1") ||
			strings.Contains(scrapeHandler(t, m), "bsetup_push_bus_disconnect_total 2")
	}, 3*time.Second, 10*time.Millisecond, "разрыв шины обязан считаться")
	assert.Containsf(t, out.String(), "связь с шиной потеряна", "разрыв шины обязан оставить запись")
}

// Каждый шаг остановки, не уложившийся в срок или отказавший, оставляет
// запись error, а сама остановка доходит до конца: сессии, публикации,
// фоновые циклы, снятие записи процесса, закрытие драйвера.
func TestStopperLogsEveryUnfinishedStep(t *testing.T) {
	out := &syncBuffer{}
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })

	stopper{
		cfg:      config.Server{ShutdownTimeout: config.Duration(100 * time.Millisecond)},
		restart:  func(context.Context) int { return 0 },
		release:  func() {},
		sessions: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
		publications: func(context.Context) error {
			return errors.New("очередь конвейера публикаций арендатора \"a\"")
		},
		background: func() { <-stuck },
		retire:     func(context.Context) error { return errors.New("присутствие недоступно") },
		shelf: &shelf{log: slog.New(slog.NewJSONHandler(out, nil)), items: []shelved{{name: "store", close: func() error {
			<-stuck
			return nil
		}}}},
		log: slog.New(slog.NewJSONHandler(out, nil)),
	}.run()

	log := out.String()
	for _, msg := range []string{
		"WebSocket-сессии не завершились в отведённый таймаут",
		"публикации не дождались в отведённый таймаут",
		"фоновые циклы не остановились в отведённый таймаут: драйвер не отвечает",
		"запись процесса не снята из реестра присутствия",
		"драйвер не закрылся в отведённый таймаут",
	} {
		assert.Containsf(t, log, msg, "незавершённый шаг остановки обязан оставить запись %q", msg)
	}
	assert.Equalf(
		t,
		"остановка завершена",
		lastRecord(t, log)["msg"],
		"остановка доходит до конца и пишет об этом последней",
	)
}
