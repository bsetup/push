package tenant

import (
	"context"
	"log/slog"

	"bsetup-push/internal/config"
)

// Валидатор конфига не видит объединение с таблицей; одинаковые
// предупреждения повторных загрузок подавляются до исчезновения причины.
func (r *Registry) warnReach(ctx context.Context, snap *snapshot) {
	for _, w := range r.unwarned(snap) {
		t := snap.list[w.Index]
		r.log.LogAttrs(
			ctx,
			slog.LevelWarn,
			"арендатор "+w.Issue.Summary(),
			slog.String("tenant", t.ID),
			slog.Int("tenants", len(snap.list)),
			slog.String("reason", w.Issue.Advice(t.ID)),
		)
	}
}

// Журнал пишется после освобождения блокировки.
func (r *Registry) unwarned(snap *snapshot) []config.ReachWarning {
	r.mu.Lock()
	defer r.mu.Unlock()

	var fresh []config.ReachWarning
	now := map[string]bool{}
	for _, w := range config.ReachWarnings(snap.cloud, reachRules(snap.list)) {
		t := snap.list[w.Index]
		key := t.ID + "/" + string(w.Issue)
		now[key] = true
		if !r.warned[key] {
			fresh = append(fresh, w)
		}
	}
	r.warned = now
	return fresh
}

func reachRules(list []Tenant) []config.Tenant {
	out := make([]config.Tenant, 0, len(list))
	for _, t := range list {
		out = append(out, config.Tenant{ID: t.ID, Hosts: t.Hosts, Enabled: t.Enabled, PublishAuth: t.PublishAuth})
	}
	return out
}
