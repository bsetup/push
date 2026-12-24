package app

import (
	"context"

	"bsetup-push/internal/config"
)

// Миграции могут превысить TimeoutStartSec; extendWhile продлевает срок старта.
func openBackends(
	ctx context.Context,
	cfg config.Config,
	deps driverDeps,
	shelf *shelf,
	notify *notifier,
) (store, bus, presence, tenantSet, error) {
	var (
		st      store
		bs      bus
		pr      presence
		tenants tenantSet
	)
	err := notify.extendWhile(ctx, statusOpeningPorts, func() (err error) {
		st, bs, pr, err = buildDrivers(ctx, cfg, deps, shelf)
		return err
	})
	if err != nil {
		return nil, nil, nil, tenantSet{}, err
	}
	err = notify.extendWhile(ctx, statusLoadingTenants, func() (err error) {
		tenants, err = loadTenants(ctx, cfg, readWrite, deps.Logger)
		return err
	})
	if err != nil {
		return nil, nil, nil, tenantSet{}, err
	}
	shelf.put("tenants", func() error { tenants.close(); return nil })
	return st, bs, pr, tenants, nil
}
