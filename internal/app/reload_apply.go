package app

import (
	"context"
	"log/slog"
	"slices"

	"bsetup-push/internal/config"
	"bsetup-push/internal/stats"
)

// hangup перечитывает конфигурацию по одному SIGHUP: берёт окружение
// (переданное подкомандой reload или действующий снимок), загружает набор
// файлов, перечитывает пары TLS слушателей и применяет арендаторов
// (applyTenants).
//
// Пары TLS перечитываются при любом итоге набора: отказ арендаторов или таблицы
// замену сертификата не блокирует, а отказ пары не отвергает арендаторов
// (FR-63, ADR-0077). Их запись идёт раньше записи об итоге арендаторов, и та
// остаётся последней записью перечитывания.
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

// hangupOutcome — итог одного SIGHUP. Нулевое значение — арендаторы не
// применены, пары не отвергнуты. hangup заполняет переданный итог по месту:
// паника applyTenants не стирает уже записанный отказ пары TLS.
type hangupOutcome struct {
	tenantsApplied bool
	pairsRefused   bool
}

// fresh собирает свежий набор файлов с окружением перечитывания; env и
// handed — окружение и признак, что его передала подкоманда reload.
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

// applyTenants применяет арендаторов свежего набора fresh: пересадка на
// настройки работающего процесса и подмена списка источника конфигурации с
// перезагрузкой реестра. Отказ любого шага оставляет всё как было
// (арендаторов, их список у источника, снимок окружения) и уходит в запись
// error и счётчик (NFR-13).
//
// Живые сессии отключённого, удалённого или сменившего ключ арендатора
// доживают с тем арендатором, с которым подключились, — до переподключения;
// новые запросы видят новый набор сразу.
//
// applied — набор применён; false — отказ или перечитывание прервала
// остановка процесса.
func (r *reloader) applyTenants(ctx context.Context, fresh config.Config, env environment, handed bool) (applied bool) {
	next, err := r.running.WithTenantsOf(fresh)
	if err != nil {
		return r.refuse(err)
	}
	// Всё, что считается по наборам, считается до применения: после него
	// остаются присваивания и записи, у перечитывания один итог, и паника
	// после счётчика applied дала бы ещё и отказ.
	list := next.TenantList
	if r.listed == nil {
		list = nil // tenants.source = "sql": арендаторов файла процесс не берёт
	}
	added, removed, changed := tenantChanges(r.applied, list)
	sections := config.RestartRequired(r.running, fresh)
	if err := r.apply(ctx, list); err != nil {
		if ctx.Err() != nil {
			// Перезагрузку реестра прервала остановка процесса: это не отказ
			// набора, и процессу, который уходит, перечитывать незачем.
			return false
		}
		return r.refuse(err)
	}
	r.env = env
	// Предупреждение идёт раньше записи об итоге: итог — последняя запись
	// перечитывания, и по нему видно, что оно закончилось.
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

// environment — окружение перечитывания: переданное подкомандой reload, если
// она его оставила (handed), иначе действующий снимок.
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

// apply кладёт список арендаторов конфигурации источнику и перезагружает
// реестр. Отказ реестра возвращает источнику прежний список: иначе отвергнутый
// набор применило бы следующее перечитывание таблицы; панику реестра так же
// разбирает guarded. При tenants.source = "sql" арендаторов файла нет —
// перезагружается только таблица.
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

// refuse записывает отказ перечитывания и отвечает false — набор не применён.
// Пары TLS отказ не касается: их итог — своя запись.
func (r *reloader) refuse(err error) bool {
	r.metrics.ConfigReloaded(stats.ReloadRefused)
	r.log.Error("перечитывание конфигурации отвергнуто: действуют прежние арендаторы; пары TLS перечитываются отдельно",
		slog.Any("error", err))
	return false
}

// tenantChanges — id арендаторов конфигурации, добавленных, удалённых и
// изменённых между списками before и after. Изменён — любым полем, ключом
// тоже; в запись идут только id, ключ — никогда (NFR-22). Срезы не nil: в
// журнале пустой список — [], а не null.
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

// sameTenant — арендаторы совпадают всем, с чем работает реестр: и
// способом защиты публикации с секретом и путём его файла (ADR-0075).
func sameTenant(a, b config.Tenant) bool {
	return a.Name == b.Name && a.Key == b.Key && a.KeyFile == b.KeyFile && a.Algo == b.Algo &&
		slices.Equal(a.Hosts, b.Hosts) && a.ClientID == b.ClientID && a.Enabled == b.Enabled && a.Limits == b.Limits &&
		a.PublishAuth == b.PublishAuth && a.PublishSecret == b.PublishSecret && a.PublishSecretFile == b.PublishSecretFile
}
