package app

import (
	"context"
	"log/slog"
	"slices"

	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
)

// Отказ TLS не отклоняет арендаторов и наоборот (ADR-0077).
func (r *reloader) hangup(ctx context.Context, out *hangupOutcome) {
	fresh, env, handed, err := r.fresh()
	var listeners []config.Listener // nil — набор не собран: путь пары сверять не с чем
	if err == nil {
		listeners = fresh.Listeners
	}
	out.pairsRefused = !r.certs.reload(listeners)
	if err != nil {
		r.refuse(err)
		return
	}
	out.tenantsApplied = r.applyTenants(ctx, fresh, env, handed)
}

// Итог заполняется по месту, чтобы паника не стёрла отказ TLS.
type hangupOutcome struct {
	tenantsApplied bool
	pairsRefused   bool
}

func (r *reloader) fresh() (cfg config.Config, env environment, handed bool, err error) {
	env, handed, err = r.environment()
	if err != nil {
		return config.Config{}, env, false, err
	}
	cfg, warnings, err := r.load(env.lookup, env.list())
	for _, w := range warnings {
		r.log.Warn("предупреждение конфигурации", slog.String("warning", w))
	}
	return cfg, env, handed, err
}

func (r *reloader) applyTenants(ctx context.Context, fresh config.Config, env environment, handed bool) (applied bool) {
	next, err := r.running.WithTenantsOf(fresh)
	if err != nil {
		return r.refuse(err)
	}
	// Вычисления до применения не допускают applied и отказа в одном цикле.
	list := next.TenantList
	if r.listed == nil {
		list = nil
	}
	added, removed, changed := tenantChanges(r.applied, list)
	sections := config.RestartRequired(r.running, fresh)
	if err := r.apply(ctx, list); err != nil {
		if ctx.Err() != nil {
			return false
		}
		return r.refuse(err)
	}
	r.env = env
	// Итог перечитывания должен оставаться последней записью.
	if len(sections) > 0 {
		r.log.Warn("изменения вне арендаторов не применены: нужен перезапуск", slog.Any("sections", sections))
	}
	r.metrics.ConfigReloaded(stats.ReloadApplied)
	r.log.Info("конфигурация перечитана",
		slog.Bool("handoff", handed),
		slog.Any("added", added),
		slog.Any("removed", removed),
		slog.Any("changed", changed))
	return true
}

func (r *reloader) environment() (env environment, handed bool, err error) {
	if r.dir == "" {
		return r.env, false, nil
	}
	env, handed, err = takeHandoff(r.dir)
	if err != nil || !handed {
		return r.env, false, err
	}
	return env, true, nil
}

// При отказе восстанавливается список, чтобы опрос не применил отвергнутый.
func (r *reloader) apply(ctx context.Context, list []config.Tenant) error {
	if r.listed == nil {
		return r.reloadRegistry(ctx)
	}
	r.listed.Replace(list)
	if err := r.reloadRegistry(ctx); err != nil {
		r.listed.Replace(r.applied)
		return err
	}
	r.applied = list
	return nil
}

func (r *reloader) refuse(err error) bool {
	r.metrics.ConfigReloaded(stats.ReloadRefused)
	r.log.Error("перечитывание конфигурации отвергнуто: действуют прежние арендаторы; пары TLS перечитываются отдельно",
		slog.Any("error", err))
	return false
}

// Пустые срезы дают [] вместо null в журнале.
func tenantChanges(before, after []config.Tenant) (added, removed, changed []string) {
	added, removed, changed = []string{}, []string{}, []string{}
	old := make(map[string]config.Tenant, len(before))
	for _, t := range before {
		old[t.ID] = t
	}
	kept := make(map[string]bool, len(after))
	for _, t := range after {
		kept[t.ID] = true
		switch prev, ok := old[t.ID]; {
		case !ok:
			added = append(added, t.ID)
		case !sameTenant(prev, t):
			changed = append(changed, t.ID)
		}
	}
	for _, t := range before {
		if !kept[t.ID] {
			removed = append(removed, t.ID)
		}
	}
	return added, removed, changed
}

func sameTenant(a, b config.Tenant) bool {
	return a.Name == b.Name && a.Key == b.Key && a.KeyFile == b.KeyFile && a.Algo == b.Algo &&
		slices.Equal(a.Hosts, b.Hosts) && a.ClientID == b.ClientID && a.Enabled == b.Enabled && a.Limits == b.Limits &&
		a.PublishAuth == b.PublishAuth && a.PublishSecret == b.PublishSecret && a.PublishSecretFile == b.PublishSecretFile
}
