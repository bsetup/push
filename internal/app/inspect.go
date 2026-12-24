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

type InspectOptions struct {
	Tenant string

	Channel string

	History bool
	Since   string

	Presence  bool
	Processes bool
	Tenants   bool

	Out    io.Writer
	Logger *slog.Logger
}

type inspectTarget struct {
	tenant string
	refs   []channel.Ref
	cursor protocol.MessageID
}

type inspectDrivers struct {
	store    store
	presence presence
}

func Inspect(ctx context.Context, cfg config.Config, o InspectOptions) error {
	if err := o.validate(); err != nil {
		return err
	}
	logger := o.logger()

	set, err := loadTenants(ctx, cfg, readOnly, logger)
	if err != nil {
		return err
	}
	defer set.close()
	tenants := set.registry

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

func findTenant(reg *tenant.Registry, id string) (*tenant.Tenant, error) {
	all := reg.All()
	for i := range all {
		if all[i].ID == id {
			return &all[i], nil
		}
	}
	return nil, fmt.Errorf("арендатор %q не найден среди %d известных: список — inspect -tenants", id, len(all))
}

func (o InspectOptions) open(ctx context.Context, cfg config.Config, logger *slog.Logger) (inspectDrivers, error) {
	var (
		drivers inspectDrivers
		err     error
	)
	deps := driverDeps{Limits: cfg.Limits, Metrics: stats.NewMetrics(), Logger: logger, ReadOnly: true}

	if o.Channel != "" || o.Processes {
		if drivers.presence, err = build(ctx, "presence", presenceFactories, cfg.Presence, deps); err != nil {
			return inspectDrivers{}, err
		}
	}
	if o.Channel != "" {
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
