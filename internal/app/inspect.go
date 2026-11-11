package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/tenant"
)

// Подкоманда inspect: чтение состояния установки теми же портами, которыми
// пользуется рантайм (FR-50, ADR-0029). Отдельного пути чтения — «сходить в
// таблицу истории напрямую» — здесь нет вовсе: он был бы у каждого драйвера
// свой, разъезжался бы с рабочим и врал бы ровно тогда, когда его читают, то
// есть при разборе происшествия.
//
// Изменять состояние inspect не умеет: из портов вызываются только читающие
// методы, запись процесса в реестр присутствия не публикуется, сборщик мусора
// не запускается, слушатели не открываются. Драйверы и база арендаторов
// открываются только на чтение (ADR-0041): файл SQLite, которого нет, не
// создаётся, схема не мигрирует.

// InspectOptions — что показать и куда написать.
type InspectOptions struct {
	// Tenant — арендатор, чьё состояние читается. Обязателен вместе с
	// Channel: у каждого арендатора своё пространство ключей (FR-43), и
	// умолчание «default» на многопортальной установке молча читало бы чужое.
	Tenant string

	// Channel — значение CHANNEL_ID в грамматике клиента: разбирается тем же
	// кодом, что и запрос (docs/compatibility.md §3.1).
	Channel string

	// History включает выдачу хранящихся сообщений канала, Since задаёт курсор
	// докачки — тот же, что у клиента в параметре mid.
	History bool
	Since   string

	// Presence включает подробные метки присутствия по частям канала,
	// Processes — список живых процессов, Tenants — список арендаторов.
	Presence  bool
	Processes bool
	Tenants   bool

	Out    io.Writer
	Logger *slog.Logger
}

// inspectTarget — разобранный запрос: чьё состояние читать и по каким каналам.
type inspectTarget struct {
	tenant string
	refs   []channel.Ref
	cursor protocol.MessageID
}

// inspectDrivers — открытые порты. Шины среди них нет: доставка между
// инстансами состояния не хранит, и читать в ней нечего.
type inspectDrivers struct {
	store    store
	presence presence
}

// Inspect собирает отчёт по запросу и пишет его в o.Out.
func Inspect(ctx context.Context, cfg config.Config, o InspectOptions) error {
	if err := o.validate(); err != nil {
		return err
	}
	logger := o.logger()

	// Реестр арендаторов собирается из тех же источников, что и у рантайма:
	// арендатор, заведённый строкой в таблице БД, обязан быть виден наравне с
	// записанным в [[tenant]] (FR-50).
	tenants, closeTenants, err := loadTenants(ctx, cfg, readOnly, logger)
	if err != nil {
		return err
	}
	defer closeTenants(logger)

	target, err := o.target(tenants)
	if err != nil {
		return err
	}

	drivers, err := o.open(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer drivers.close(logger)

	if err := o.report(ctx, drivers, target); err != nil {
		return err
	}
	if o.Tenants {
		printTenants(o.Out, tenants.All())
	}
	return nil
}

// validate проверяет сочетание флагов до открытия чего бы то ни было: отказ по
// опечатке в командной строке не должен стоить подключения к СУБД.
func (o InspectOptions) validate() error {
	if o.Channel == "" && !o.Processes && !o.Tenants {
		return errors.New("нечего показывать: нужен -channel, -processes или -tenants")
	}
	if o.Channel == "" {
		switch {
		case o.History:
			return errors.New("-history работает только вместе с -channel")
		case o.Presence:
			return errors.New("-presence работает только вместе с -channel")
		}
	}
	if o.Since != "" && !o.History {
		return errors.New("-since задаёт курсор докачки и работает только вместе с -history")
	}
	if o.Channel != "" && o.Tenant == "" {
		return errors.New("-channel требует -tenant: пространство ключей у каждого арендатора своё (FR-43)")
	}
	return nil
}

func (o InspectOptions) logger() *slog.Logger {
	if o.Logger != nil {
		return o.Logger
	}
	return slog.Default()
}

// target разбирает запрос до открытия драйверов. CHANNEL_ID разбирается
// проверяющим арендатора и с verifySignature = false — так же, как на
// доверенном маршруте /pub/: подпись пары private:public проверяется всегда
// (FR-06), а одиночный приватный канал эксплуатант приносит из журнала, где
// подписи при нём нет.
func (o InspectOptions) target(tenants *tenant.Registry) (inspectTarget, error) {
	if o.Channel == "" {
		return inspectTarget{}, nil
	}

	t, err := findTenant(tenants, o.Tenant)
	if err != nil {
		return inspectTarget{}, err
	}
	refs, err := t.Verifier().ParseChannelID(o.Channel, false)
	if err != nil {
		return inspectTarget{}, fmt.Errorf("CHANNEL_ID %q: %w", o.Channel, err)
	}

	target := inspectTarget{tenant: t.ID, refs: refs}
	if o.Since != "" {
		if target.cursor, err = protocol.ParseMessageID(o.Since); err != nil {
			return inspectTarget{}, fmt.Errorf("-since %q: %w", o.Since, err)
		}
	}
	return target, nil
}

// findTenant ищет арендатора по идентификатору. Резолюция рантайма
// (KeyResolver) здесь не годится: она отвечает на вопрос запроса — «чей это
// clientId или Host», — а эксплуатант называет арендатора прямо.
func findTenant(reg *tenant.Registry, id string) (*tenant.Tenant, error) {
	all := reg.All()
	for i := range all {
		if all[i].ID == id {
			return &all[i], nil
		}
	}
	return nil, fmt.Errorf("арендатор %q не найден среди %d известных: список — inspect -tenants", id, len(all))
}

// open поднимает ровно те порты, которые нужны запросу: список арендаторов
// читается и на машине, где ни СУБД, ни Redis не отвечают, и требовать их ради
// него значило бы отнять диагностику там, где она нужнее всего.
func (o InspectOptions) open(ctx context.Context, cfg config.Config, logger *slog.Logger) (inspectDrivers, error) {
	var (
		drivers inspectDrivers
		err     error
	)
	// Метрики drivers собирает, потому что их требует общая подпись фабрик;
	// реестр здесь свой и никуда не отдаётся — эта запись процесса живёт
	// столько же, сколько сама команда.
	deps := driverDeps{Limits: cfg.Limits, Metrics: stats.NewMetrics(), Logger: logger, ReadOnly: true}

	if len(o.Channel) > 0 || o.Processes {
		if drivers.presence, err = build(ctx, "presence", presenceFactories, cfg.Presence, deps); err != nil {
			return inspectDrivers{}, err
		}
	}
	if len(o.Channel) > 0 {
		if drivers.store, err = build(ctx, "store", storeFactories, cfg.Store, deps); err != nil {
			drivers.close(logger)
			return inspectDrivers{}, err
		}
	}
	return drivers, nil
}

func (d inspectDrivers) close(logger *slog.Logger) {
	if d.store != nil {
		closeDriver(logger, "store", d.store)
	}
	if d.presence != nil {
		closeDriver(logger, "presence", d.presence)
	}
}
